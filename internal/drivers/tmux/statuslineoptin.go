package tmux

import (
	"os"
	"path/filepath"
	"slices"
	"time"

	fleet "github.com/futurelastic/muster"
)

// Remembering which conversations were started with the status line relay (muster
// #594), so a resume keeps the opt-in.
//
// # Why a resume loses it without this
//
// A resume is a new create. It carries `resume: <conversation id>` and, unless the
// caller repeats it, no `statusLinePlanLimits`, so the new session follows the
// machine's setting and starts without the relay: it stops reporting, and the
// credential row's figures age out. The opt-in belongs to the conversation, not to
// the tmux session that happened to host it first, so that is what is remembered.
//
// # Precedence
//
// An explicit value on the resuming create wins, either way. Failing that, a
// remembered opt-in. Failing that, the machine's setting. The remembered value is
// treated like the machine's: "when you can". It never makes a create fail, so a
// resume on a build or a state directory that cannot relay starts without it, and a
// resuming create whose own settings name `statusLine` keeps its own.
//
// # What is remembered, and from where
//
// Only an opt-IN. A session that was started opted out, or with nobody having
// asked, leaves no record, and its resume follows whatever the machine says then.
// The evidence a live session was started with the relay is its directory under the
// state directory (prepareStatusLine writes it, and only for an opted-in session),
// so List reads that and the resolved conversation id and writes the pair down. That
// covers a session this service adopted after a restart, which no create here ever
// saw. A session that ends before any listing resolved its conversation is not
// remembered.
//
// Durable when a state store is configured, in memory otherwise; its own file, as
// each of the sibling records is. Kept far longer than those (a conversation may be
// resumed weeks later) and swept by age since it was last seen.

// statusLineOptInRetention is how long a conversation's opt-in is kept after a
// session on it was last seen.
const statusLineOptInRetention = 90 * 24 * time.Hour

// statusLineOptInRefresh is how stale a record may be before a listing writes it
// again, so a long-lived session does not rewrite the file on every read.
const statusLineOptInRefresh = 24 * time.Hour

const statusLineOptInFileName = "statusline-optin"

// statusLineOptInRecord is one conversation's remembered opt-in.
type statusLineOptInRecord struct {
	At time.Time `json:"at"`
}

type statusLineOptInFile struct {
	Records map[string]statusLineOptInRecord `json:"records"`
}

// noteStatusLineOptIn records the conversation a listed session resolved to, when
// that session was started with the relay. Called from List with the relay
// directories the session's start command names (relayedDirs, muster #755) and
// the conversation just resolved.
func (d *Driver) noteStatusLineOptIn(dirs []string, conv *fleet.ConversationRef) {
	if conv == nil || !conv.Known || conv.ID == "" {
		return
	}
	root, why := d.statusLineRoot()
	if why != "" {
		return
	}
	if !slices.ContainsFunc(dirs, func(id string) bool {
		_, err := os.Stat(filepath.Join(root, id, "settings.json"))
		return err == nil
	}) {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now()
	if rec, ok := d.statusLineOptIns[conv.ID]; ok && now.Sub(rec.At) < statusLineOptInRefresh {
		return
	}
	if d.statusLineOptIns == nil {
		d.statusLineOptIns = map[string]statusLineOptInRecord{}
	}
	d.statusLineOptIns[conv.ID] = statusLineOptInRecord{At: now}
	d.sweepStatusLineOptInsLocked()
	d.saveStatusLineOptInsLocked()
}

// statusLineOptInFor reports whether a conversation was last run with the relay.
func (d *Driver) statusLineOptInFor(conversation string) bool {
	if conversation == "" {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sweepStatusLineOptInsLocked()
	_, ok := d.statusLineOptIns[conversation]
	return ok
}

// sweepStatusLineOptInsLocked drops records past the retention. Caller holds d.mu.
func (d *Driver) sweepStatusLineOptInsLocked() {
	now := d.now()
	for id, rec := range d.statusLineOptIns {
		if now.Sub(rec.At) > statusLineOptInRetention {
			delete(d.statusLineOptIns, id)
		}
	}
}

func (d *Driver) saveStatusLineOptInsLocked() {
	if d.store == nil {
		return
	}
	_ = d.store.Save(statusLineOptInFileName, statusLineOptInFile{Records: d.statusLineOptIns})
}

// loadStatusLineOptIns restores the records at startup.
func (d *Driver) loadStatusLineOptIns() {
	if d.store == nil {
		return
	}
	var f statusLineOptInFile
	found, err := d.store.Load(statusLineOptInFileName, &f)
	if err != nil || !found || len(f.Records) == 0 {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.statusLineOptIns = f.Records
	d.sweepStatusLineOptInsLocked()
	d.saveStatusLineOptInsLocked()
}

// resumedStatusLineOptIn is whether spec is a resume of a conversation that ran
// with the relay, and nothing about spec says otherwise.
func (d *Driver) resumedStatusLineOptIn(spec fleet.SessionSpec) bool {
	if spec.Resume == "" || !d.canRelayStatusLine() {
		return false
	}
	if slices.Contains(fleet.LaunchSettingsKeys(spec.Settings), "statusLine") {
		return false
	}
	return d.statusLineOptInFor(string(spec.Resume))
}
