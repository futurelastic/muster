package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/futurelastic/muster/internal/humanproof"
)

// Trusting an issuer's key list without hand-editing JSON (muster #742).
//
// humanProof.trust names the files of keys whose signed human proofs a machine
// believes (#565). An installer had no supported way to add one: the only route
// was editing the config by hand, with no check that the file holds a key and
// no backup. This is the same kind of local subcommand as `principal grant`: it
// edits the file the operator could already edit, so it gives nobody anything
// they did not have, and there is no HTTP route for it.
//
// It writes humanProof.trust and nothing else. humanRelay, every principal's
// grants and humanProof.people stay as they are.
//
// Which files are listed is read when the service starts (reload.go,
// restartOnly), so the command cannot make a running service pick a change up.
// It says whether a restart is needed instead.

// maxKeyListBytes bounds the file the command reads. A key list is a few
// hundred bytes per key.
const maxKeyListBytes = 1 << 20

// runHumanProof handles `muster human-proof ...` and reports whether it
// consumed the invocation.
func runHumanProof(args []string, getenv func(string) string, out io.Writer) (handled bool, err error) {
	if len(args) == 0 || args[0] != "human-proof" {
		return false, nil
	}
	path, rest, done, err := groupArgs("human-proof", args[1:], out)
	if done || err != nil {
		return true, err
	}
	p, done, err := parseVerb(path, rest, out)
	if done || err != nil {
		return true, err
	}
	switch {
	case path == "human-proof list":
		err = noArgs(path, p.pos)
	case len(p.pos) != 1:
		err = badUsage(path, "name one absolute path")
	}
	if err != nil {
		return true, err
	}
	cfgPath := p.Config
	if cfgPath == "" {
		cfgPath = getenv("FLEET_CONFIG")
	}
	if cfgPath == "" {
		return true, errors.New("no config: set FLEET_CONFIG or pass --config=PATH")
	}
	if path == "human-proof list" {
		return true, listTrust(cfgPath, p.JSON, out)
	}
	list := p.pos[0]
	if !filepath.IsAbs(list) {
		return true, fmt.Errorf("%q is not an absolute path", list)
	}
	return true, editTrust(trustEdit{
		cfgPath: cfgPath, path: list, remove: path == "human-proof untrust",
		stateDir: getenv("FLEET_STATE_DIR"), now: time.Now(),
	}, out)
}

type trustEdit struct {
	cfgPath  string
	path     string
	remove   bool
	stateDir string
	now      time.Time
}

func editTrust(e trustEdit, out io.Writer) error {
	keys := 0
	if !e.remove {
		// Read BEFORE the config is touched: a list that cannot be read or holds
		// no key would trust nothing, which is not what was asked for.
		n, err := keyListCount(e.path)
		switch {
		case err != nil:
			return fmt.Errorf("not trusting %s: %w; nothing written", e.path, err)
		case n == 0:
			return fmt.Errorf("not trusting %s: it holds no usable Ed25519 key; nothing written", e.path)
		}
		keys = n
	}

	raw, err := os.ReadFile(e.cfgPath)
	if err != nil {
		return fmt.Errorf("reading %s: %w", e.cfgPath, err)
	}
	doc, err := decodeConfigDoc(e.cfgPath, raw)
	if err != nil {
		return err
	}
	if !e.remove {
		return editTrustAdd(e, keys, raw, doc, out)
	}
	return editTrustRemove(e, raw, doc, out)
}

// editTrustAdd trusts e.path in doc and writes it. The doc edit is trustAddOnce,
// shared with `muster principal ensure`, so both go through the same code; the
// write stays here so `principal ensure` can land this and a principal edit in
// one write.
func editTrustAdd(e trustEdit, keys int, raw []byte, doc map[string]any, out io.Writer) error {
	added, err := trustAddOnce(e.cfgPath, doc, e.path)
	if err != nil {
		return err
	}
	if !added {
		fmt.Fprintf(out, "no change: %s is already trusted (%d key(s))\n", e.path, keys)
		fmt.Fprint(out, trustServiceLine(e.stateDir, raw, false))
		return nil
	}
	backup, err := replaceConfig(e.cfgPath, raw, doc, e.now)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "trusted %s, %d key(s) (backup: %s)\n", e.path, keys, backup)
	written, err := os.ReadFile(e.cfgPath)
	if err != nil {
		return fmt.Errorf("the change is written, but %s cannot be read back: %w", e.cfgPath, err)
	}
	fmt.Fprint(out, trustServiceLine(e.stateDir, written, true))
	return nil
}

// editTrustRemove takes e.path out of humanProof.trust in doc and writes it.
func editTrustRemove(e trustEdit, raw []byte, doc map[string]any, out io.Writer) error {
	blockKey, err := foldKey(doc, "humanProof")
	if err != nil {
		return err
	}
	block, ok := doc[blockKey].(map[string]any)
	if !ok && doc[blockKey] != nil {
		return fmt.Errorf("%s: humanProof is not an object; fix that by hand first", e.cfgPath)
	}
	if block == nil {
		fmt.Fprintf(out, "no change: %s is not in humanProof.trust\n", e.path)
		fmt.Fprint(out, trustServiceLine(e.stateDir, raw, false))
		return nil
	}
	trustKey, err := foldKey(block, "trust")
	if err != nil {
		return err
	}
	list, ok := block[trustKey].([]any)
	if !ok && block[trustKey] != nil {
		return fmt.Errorf("%s: humanProof.trust is not a list; fix that by hand first", e.cfgPath)
	}

	kept := []any{}
	listed := false
	for _, entry := range list {
		p, ok := entry.(string)
		if !ok {
			return fmt.Errorf("%s: humanProof.trust holds an entry that is not a string; fix that by hand first", e.cfgPath)
		}
		if filepath.Clean(p) == filepath.Clean(e.path) {
			listed = true
			continue
		}
		kept = append(kept, p)
	}

	switch {
	case !listed:
		fmt.Fprintf(out, "no change: %s is not in humanProof.trust\n", e.path)
		fmt.Fprint(out, trustServiceLine(e.stateDir, raw, false))
		return nil
	case len(kept) > 0:
		block[trustKey] = kept
	default:
		// The last list. An empty humanProof.trust does not load, so the whole
		// block goes, unless that would take something else with it.
		peopleKey, err := foldKey(block, "people")
		if err != nil {
			return err
		}
		if p, _ := block[peopleKey].(string); p != "" {
			return fmt.Errorf("%s is the last trusted list and humanProof.people is set; removing the block would drop "+
				"that setting too. Trust another list first, or remove humanProof by hand; nothing written", e.path)
		}
		relayKey, err := foldKey(doc, "humanRelay")
		if err != nil {
			return err
		}
		if doc[relayKey] == humanRelayModeProofOnly {
			return fmt.Errorf("%s is the last trusted list and humanRelay is %q, which needs one: no input could ever be "+
				"a person's own turn. Trust another list first, or change humanRelay; nothing written", e.path, humanRelayModeProofOnly)
		}
		delete(doc, blockKey)
	}

	backup, err := replaceConfig(e.cfgPath, raw, doc, e.now)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "removed %s from humanProof.trust (backup: %s)\n", e.path, backup)
	written, err := os.ReadFile(e.cfgPath)
	if err != nil {
		return fmt.Errorf("the change is written, but %s cannot be read back: %w", e.cfgPath, err)
	}
	fmt.Fprint(out, trustServiceLine(e.stateDir, written, true))
	return nil
}

// trustAddOnce leaves doc's humanProof.trust holding path, and reports whether
// that added it (false means path was already listed). It reads and writes no
// file: the caller owns the write, so one command can put this and a principal
// edit in a single atomic replace. It refuses the same shapes editTrustAdd always
// refused, and holds the case-folding rule the config loader uses.
func trustAddOnce(cfgPath string, doc map[string]any, path string) (bool, error) {
	blockKey, err := foldKey(doc, "humanProof")
	if err != nil {
		return false, err
	}
	block, ok := doc[blockKey].(map[string]any)
	if !ok && doc[blockKey] != nil {
		return false, fmt.Errorf("%s: humanProof is not an object; fix that by hand first", cfgPath)
	}
	if block == nil {
		block = map[string]any{}
	}
	trustKey, err := foldKey(block, "trust")
	if err != nil {
		return false, err
	}
	list, ok := block[trustKey].([]any)
	if !ok && block[trustKey] != nil {
		return false, fmt.Errorf("%s: humanProof.trust is not a list; fix that by hand first", cfgPath)
	}
	for _, entry := range list {
		p, ok := entry.(string)
		if !ok {
			return false, fmt.Errorf("%s: humanProof.trust holds an entry that is not a string; fix that by hand first", cfgPath)
		}
		if filepath.Clean(p) == filepath.Clean(path) {
			return false, nil
		}
	}
	block[trustKey] = append(list, path)
	doc[blockKey] = block
	return true, nil
}

// foldKey is the key of m that the config loader would read as name. The loader
// matches keys without regard to case, so a file that says "humanproof" has a
// humanProof block, and writing a second one beside it would lose an entry. Two
// spellings at once are refused.
func foldKey(m map[string]any, name string) (string, error) {
	found := ""
	for k := range m {
		if !strings.EqualFold(k, name) {
			continue
		}
		if found != "" {
			return "", fmt.Errorf("the config spells %q twice; fix that by hand first", name)
		}
		found = k
	}
	if found == "" {
		return name, nil
	}
	return found, nil
}

// keyListCount reads a key list the way the service does and counts its usable
// keys. Anything that is not a regular file is refused before it is opened: a
// pipe would block the command.
func keyListCount(path string) (int, error) {
	st, err := os.Stat(path)
	if err != nil {
		return 0, errors.New(redactPathErr(err))
	}
	if !st.Mode().IsRegular() {
		return 0, errors.New("it is not a regular file")
	}
	if st.Size() > maxKeyListBytes {
		return 0, fmt.Errorf("it is larger than %d bytes, which no key list is", maxKeyListBytes)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, errors.New(redactPathErr(err))
	}
	return len(humanproof.ParseKeyList(raw)), nil
}

// trustedList is one row of `muster human-proof list --json`.
type trustedList struct {
	Path  string `json:"path"`
	Keys  int    `json:"keys"`
	Error string `json:"error,omitempty"`
}

func listTrust(cfgPath string, asJSON bool, out io.Writer) error {
	c, err := loadConfig(cfgPath)
	if err != nil {
		return err
	}
	lists := []trustedList{}
	if c.HumanProof != nil {
		for _, p := range c.HumanProof.Trust {
			row := trustedList{Path: p}
			if n, err := keyListCount(p); err != nil {
				row.Error = err.Error()
			} else {
				row.Keys = n
			}
			lists = append(lists, row)
		}
	}
	if asJSON {
		return writeJSON(out, map[string]any{"trust": lists})
	}
	if c.HumanProof == nil {
		fmt.Fprintln(out, "no key list is trusted: no signed human proof verifies on this machine")
		return nil
	}
	for _, l := range lists {
		if l.Error != "" {
			fmt.Fprintf(out, "%s  0 keys, cannot be read: %s\n", l.Path, l.Error)
			continue
		}
		fmt.Fprintf(out, "%s  %d key(s)\n", l.Path, l.Keys)
	}
	return nil
}

// trustServiceLine says whether the running service has the config that is on
// disk. changed is whether this run wrote it.
//
// The service records the hash of the config it applied (reload.go). A matching
// hash is the only proof that it has this list; a different one means it does
// not. With no record at all the command cannot tell, and says so.
func trustServiceLine(stateDir string, onDisk []byte, changed bool) string {
	var st reloadStatus
	known := false
	if stateDir != "" {
		if raw, err := os.ReadFile(filepath.Join(stateDir, reloadStatusFile)); err == nil {
			known = json.Unmarshal(raw, &st) == nil && st.AppliedHash != ""
		}
	}
	hash := contentHash(onDisk)
	restart := restartCommand(runtime.GOOS, os.Getuid())
	switch {
	case known && st.AppliedHash == hash:
		return "the running service has applied the config as it is on disk; no restart is needed\n"
	case !known && !changed:
		return "cannot tell whether the running service has this list (no reload status: FLEET_STATE_DIR unset, or the " +
			"service never started with it). If it has not been restarted since the list last changed, " + restart + "\n"
	}
	line := "restart needed: which key files are trusted is read when the service starts, so a running service keeps " +
		"the list it started with. Until the restart it also refuses the config file as a whole, so principal and " +
		"peer edits wait for it too.\nTo apply it, " + restart + "\n"
	if st.Error != "" && st.RefusedHash == hash {
		line += "the running service said: " + st.Error + "\n"
	}
	return line
}

// restartCommand names the restart for a service that `muster service install`
// set up; a service run another way is restarted its own way.
func restartCommand(goos string, uid int) string {
	switch goos {
	case "linux":
		return "restart the service (as `muster service install` set it up: systemctl --user restart " + svcUnitName + ")"
	case "darwin":
		return fmt.Sprintf("restart the service (as `muster service install` set it up: launchctl kickstart -k user/%d/%s)", uid, svcLabel)
	}
	return "restart the service"
}
