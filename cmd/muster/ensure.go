package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/futurelastic/muster/internal/service"
)

// Bringing a client's principal up to date (muster #1045).
//
// # Why this exists
//
// A client's needs change between its releases: a new grant, a `kind`, a
// trusted proof key list. An install made earlier keeps its old principal.
// `principal add` refuses a name that exists, `principal grant` handles grants
// only, and no command sets `kind`, so most installs leave it empty and every
// message that client sends on its own reads `sender.kind: unknown`.
//
// One command compares the config with a file of what a client needs and adds
// what is missing. It only adds: extra grants stay, and a principal that
// already speaks as a person (human-relay or humanRelayFor) is left alone and
// reported rather than changed under it. Making a principal mints a token,
// which is `principal add`'s job, so a listed principal the config does not
// have is skipped and said.
//
// # What this deliberately is not
//
// Not a remote surface. Like `principal grant` and `human-proof trust`, it is
// the operator's local tool: it edits the file the operator could already
// edit, so it gives nobody anything they did not have, and there is no HTTP
// route for it.
//
// It is not a way to grant human-relay: the needs file may not ask for it, and
// `principal grant --allow-human-relay` stays the only route.
//
// # One write
//
// Principal edits are applied within seconds (reload.go), but which key files
// are trusted is read only at start. A run that changes both would otherwise
// leave the service on the old list until a restart. Everything is collected
// into one document and written by replaceConfig once, with one dated backup,
// so the two changes land together or not at all. Nothing is written when
// nothing is missing.

// needsVersion is the only needs file version this build reads.
const needsVersion = 1

// maxNeedsBytes bounds the needs file. It holds a handful of names and paths.
const maxNeedsBytes = 1 << 20

// needsDoc is the needs file: what a client's principal must have.
type needsDoc struct {
	// Version is required and must be 1: a later format is not read as this one.
	Version int `json:"version"`
	// Principals list the name, the kind and the grants a client needs.
	Principals []needsPrincipal `json:"principals"`
	// Trust is the absolute paths of proof key lists this machine should
	// believe, the same lists `muster human-proof trust` writes to
	// humanProof.trust.
	Trust []string `json:"trust"`
}

type needsPrincipal struct {
	Name   string   `json:"name"`
	Kind   string   `json:"kind"`
	Grants []string `json:"grants"`
}

// ensureEdit is one `muster principal ensure` request, kept apart from the flag
// parsing so a test can drive it without a process.
type ensureEdit struct {
	cfgPath  string
	from     string
	dryRun   bool
	asJSON   bool
	stateDir string
	now      time.Time
}

// runPrincipalEnsure parses `muster principal ensure ...` (args after the
// subcommand word) and applies it.
func runPrincipalEnsure(args []string, out io.Writer) error {
	p, done, err := parseVerb("principal ensure", args, out)
	if done || err != nil {
		return err
	}
	if len(p.pos) > 0 {
		return noArgs("principal ensure", p.pos)
	}
	if strings.TrimSpace(p.From) == "" {
		return badUsage("principal ensure", "name the needs file with --from=PATH")
	}
	cfgPath := p.Config
	if cfgPath == "" {
		cfgPath = os.Getenv("FLEET_CONFIG")
	}
	if cfgPath == "" {
		return errors.New("no config: set FLEET_CONFIG or pass --config=PATH")
	}
	return applyEnsure(ensureEdit{
		cfgPath: cfgPath, from: p.From, dryRun: p.DryRun, asJSON: p.JSON,
		stateDir: os.Getenv("FLEET_STATE_DIR"), now: time.Now(),
	}, out)
}

func applyEnsure(e ensureEdit, out io.Writer) error {
	rawNeeds, err := readNeedsFile(e.from)
	if err != nil {
		return err
	}
	needs, err := parseNeedsDoc(e.from, rawNeeds)
	if err != nil {
		return err
	}
	// Every refusal happens here, before the config is read for writing: a bad
	// grant name or an unreadable key list must not leave a backup behind.
	if err := validateNeeds(e.from, needs); err != nil {
		return err
	}

	raw, err := os.ReadFile(e.cfgPath)
	if err != nil {
		return fmt.Errorf("reading %s: %w", e.cfgPath, err)
	}
	doc, err := decodeConfigDoc(e.cfgPath, raw)
	if err != nil {
		return err
	}

	rep := ensureReport{From: e.from, DryRun: e.dryRun, Principals: []ensurePrincipalReport{}, Trust: []ensureTrustReport{}}

	listKey, err := foldKey(doc, "principals")
	if err != nil {
		return err
	}
	list, _ := doc[listKey].([]any)
	targets, dups, err := indexPrincipals(list)
	if err != nil {
		return err
	}

	changed := false
	for _, fp := range needs.Principals {
		if dups[fp.Name] {
			return fmt.Errorf("principal %q appears more than once in %s; fix that by hand first", fp.Name, e.cfgPath)
		}
		target := targets[fp.Name]
		if target == nil {
			rep.Principals = append(rep.Principals, ensurePrincipalReport{
				Name: fp.Name, Status: "skipped", Reason: "not in the config",
			})
			continue
		}
		row, err := ensureOnePrincipal(target, fp, &changed)
		if err != nil {
			return err
		}
		rep.Principals = append(rep.Principals, row)
	}

	for _, path := range needs.Trust {
		added, err := trustAddOnce(e.cfgPath, doc, path)
		if err != nil {
			return err
		}
		n, _ := keyListCount(path) // already validated above
		status := "present"
		if added {
			status = "added"
			changed = true
		}
		rep.Trust = append(rep.Trust, ensureTrustReport{Path: path, Keys: n, Status: status})
	}

	rep.Changed = changed
	rep.RestartNeeded = trustChanged(rep.Trust)

	switch {
	case !changed:
		if e.asJSON {
			return writeJSON(out, rep)
		}
		// A principal that is absent, or that already speaks as a person, is
		// reported even when there is nothing to write: that report is the
		// whole answer for it.
		printEnsureText(out, rep, e.cfgPath, "")
		fmt.Fprintf(out, "no change: nothing to add from %s\n", e.from)
		fmt.Fprint(out, "no restart needed: nothing changed\n")
		return nil
	case e.dryRun:
		if e.asJSON {
			return writeJSON(out, rep)
		}
		printEnsureText(out, rep, e.cfgPath, "")
		fmt.Fprint(out, "dry run: nothing written\n")
		if rep.RestartNeeded {
			fmt.Fprint(out, "a restart would be needed: which key files are trusted is read when the service starts\n")
		} else {
			fmt.Fprint(out, "no restart would be needed: a running service applies principal changes within seconds "+
				"(`muster doctor`, row config.reload, says whether it did)\n")
		}
		return nil
	}

	backup, err := replaceConfig(e.cfgPath, raw, doc, e.now)
	if err != nil {
		return err
	}
	rep.Written = true
	rep.Backup = backup
	if e.asJSON {
		return writeJSON(out, rep)
	}
	written, err := os.ReadFile(e.cfgPath)
	if err != nil {
		return fmt.Errorf("the change is written, but %s cannot be read back: %w", e.cfgPath, err)
	}
	printEnsureText(out, rep, e.cfgPath, backup)
	if rep.RestartNeeded {
		fmt.Fprint(out, trustServiceLine(e.stateDir, written, true))
	} else {
		fmt.Fprint(out, reloadAppliedLine(e.stateDir, raw))
	}
	return nil
}

// trustChanged reports whether any key list was added. Only a change there
// needs a restart; a principal edit is applied within seconds.
func trustChanged(trust []ensureTrustReport) bool {
	for _, t := range trust {
		if t.Status == "added" {
			return true
		}
	}
	return false
}

// indexPrincipals names every principal in a raw principals list, keyed the way
// the loader reads the key, and records a name that appears twice.
func indexPrincipals(list []any) (targets map[string]map[string]any, dups map[string]bool, err error) {
	targets, dups = map[string]map[string]any{}, map[string]bool{}
	for _, entry := range list {
		m, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		nameKey, err := foldKey(m, "name")
		if err != nil {
			return nil, nil, err
		}
		name, _ := m[nameKey].(string)
		if name == "" {
			continue
		}
		if _, seen := targets[name]; seen {
			dups[name] = true
			continue
		}
		targets[name] = m
	}
	return targets, dups, nil
}

// ensureOnePrincipal adds fp's missing grants to target and sets its kind when
// the config has none, and reports what it did. A principal that already speaks
// as a person is reported and left alone.
func ensureOnePrincipal(target map[string]any, fp needsPrincipal, changed *bool) (ensurePrincipalReport, error) {
	relayKey, err := foldKey(target, "humanRelayFor")
	if err != nil {
		return ensurePrincipalReport{}, err
	}
	if refs, ok := target[relayKey].([]any); ok && len(refs) > 0 {
		return ensurePrincipalReport{
			Name: fp.Name, Status: "skipped", Reason: "it lists humanRelayFor; not changed",
		}, nil
	}

	grantsKey, err := foldKey(target, "grants")
	if err != nil {
		return ensurePrincipalReport{}, err
	}
	var held []string
	if gs, ok := target[grantsKey].([]any); ok {
		for _, g := range gs {
			s, ok := g.(string)
			if !ok {
				return ensurePrincipalReport{}, fmt.Errorf("principal %q has a grant that is not a string; fix that by hand first", fp.Name)
			}
			held = append(held, s)
		}
	}
	if contains(held, string(service.GrantHumanRelay)) {
		return ensurePrincipalReport{
			Name: fp.Name, Status: "skipped", Reason: "it holds human-relay; not changed",
		}, nil
	}

	row := ensurePrincipalReport{Name: fp.Name, Status: "unchanged"}
	var missing []string
	for _, g := range fp.Grants {
		if !contains(held, g) {
			missing = append(missing, g)
		}
	}
	if len(missing) > 0 {
		row.Status = "updated"
		row.GrantsAdded = missing
		target[grantsKey] = anySlice(append(append([]string(nil), held...), missing...))
		*changed = true
	}

	kindKey, err := foldKey(target, "kind")
	if err != nil {
		return ensurePrincipalReport{}, err
	}
	heldKind, _ := target[kindKey].(string)
	if fp.Kind != "" && heldKind != fp.Kind {
		row.Kind = fp.Kind
		if heldKind == "" {
			row.Status = "updated"
			row.KindAction = "set"
			target[kindKey] = fp.Kind
			*changed = true
		} else {
			// A different kind already there is kept and reported: this file
			// only adds, and the operator may have set it deliberately.
			row.KindKept = heldKind
			row.KindAction = "kept"
		}
	}
	return row, nil
}

// readNeedsFile reads the needs file, refusing anything that is not a small
// regular file before it is opened (a pipe would block the command).
func readNeedsFile(path string) ([]byte, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %s", path, redactPathErr(err))
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("reading %s: it is not a regular file", path)
	}
	if st.Size() > maxNeedsBytes {
		return nil, fmt.Errorf("reading %s: it is larger than %d bytes, which no needs file is", path, maxNeedsBytes)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %s", path, redactPathErr(err))
	}
	return raw, nil
}

func parseNeedsDoc(path string, raw []byte) (*needsDoc, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var doc needsDoc
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if doc.Version != needsVersion {
		return nil, fmt.Errorf("%s: this file must say \"version\": %d (got %d); nothing written", path, needsVersion, doc.Version)
	}
	return &doc, nil
}

// validateNeeds refuses a needs file the config loader would not accept, and
// normalizes what it writes (names and grants trimmed, duplicates dropped).
// Every read of a key list happens here, so a refusal precedes any backup.
func validateNeeds(path string, doc *needsDoc) error {
	seen := map[string]bool{}
	for i := range doc.Principals {
		p := &doc.Principals[i]
		p.Name = strings.TrimSpace(p.Name)
		p.Kind = strings.TrimSpace(p.Kind)
		if p.Name == "" {
			return fmt.Errorf("%s: principal %d has no name; nothing written", path, i+1)
		}
		if seen[p.Name] {
			return fmt.Errorf("%s: principal %q is listed twice; nothing written", path, p.Name)
		}
		seen[p.Name] = true
		if p.Kind != "" {
			if err := validPrincipalKind(p.Kind); err != nil {
				return fmt.Errorf("%s: principal %q: %w; nothing written", path, p.Name, err)
			}
		}
		var grants []string
		for _, g := range p.Grants {
			g = strings.TrimSpace(g)
			if g == "" {
				continue
			}
			if g == string(service.GrantHumanRelay) {
				return fmt.Errorf("%s: principal %q asks for %q, which only `muster principal grant --allow-human-relay` "+
					"adds; nothing written", path, p.Name, g)
			}
			if !service.ValidGrant(service.Grant(g)) {
				return fmt.Errorf("%s: principal %q: unknown grant %q; available: %s; nothing written",
					path, p.Name, g, strings.Join(grantNames(), ", "))
			}
			if !contains(grants, g) {
				grants = append(grants, g)
			}
		}
		p.Grants = grants
	}
	for _, t := range doc.Trust {
		if !filepath.IsAbs(t) {
			return fmt.Errorf("%s: %q is not an absolute path; nothing written", path, t)
		}
		switch n, err := keyListCount(t); {
		case err != nil:
			return fmt.Errorf("%s: not trusting %s: %w; nothing written", path, t, err)
		case n == 0:
			return fmt.Errorf("%s: not trusting %s: it holds no usable Ed25519 key; nothing written", path, t)
		}
	}
	return nil
}

// ensureReport is the whole result, for --json: the same facts the text names.
type ensureReport struct {
	From          string                  `json:"from"`
	DryRun        bool                    `json:"dryRun"`
	Changed       bool                    `json:"changed"`
	Written       bool                    `json:"written"`
	Backup        string                  `json:"backup,omitempty"`
	RestartNeeded bool                    `json:"restartNeeded"`
	Principals    []ensurePrincipalReport `json:"principals"`
	Trust         []ensureTrustReport     `json:"trust"`
}

type ensurePrincipalReport struct {
	Name string `json:"name"`
	// Status is "updated", "unchanged" or "skipped".
	Status      string   `json:"status"`
	GrantsAdded []string `json:"grantsAdded,omitempty"`
	Kind        string   `json:"kind,omitempty"`
	// KindAction is "set" (the config had none) or "kept" (a different kind was
	// already there); empty when the file names no kind or it already matches.
	KindAction string `json:"kindAction,omitempty"`
	KindKept   string `json:"kindKept,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

type ensureTrustReport struct {
	Path string `json:"path"`
	Keys int    `json:"keys"`
	// Status is "added" or "present".
	Status string `json:"status"`
}

// printEnsureText says what changed or would change. backup is empty for a dry
// run, which is said on its own line by the caller.
func printEnsureText(out io.Writer, rep ensureReport, cfgPath, backup string) {
	for _, p := range rep.Principals {
		switch p.Status {
		case "skipped":
			fmt.Fprintf(out, "skipped principal %q: %s\n", p.Name, p.Reason)
		case "updated":
			if len(p.GrantsAdded) > 0 {
				fmt.Fprintf(out, "added grants %s to principal %q\n", strings.Join(p.GrantsAdded, ","), p.Name)
			}
		}
		switch p.KindAction {
		case "set":
			fmt.Fprintf(out, "set kind %q on principal %q\n", p.Kind, p.Name)
		case "kept":
			fmt.Fprintf(out, "kept kind %q on principal %q (the file asks %q)\n", p.KindKept, p.Name, p.Kind)
		}
	}
	for _, t := range rep.Trust {
		if t.Status == "added" {
			fmt.Fprintf(out, "trusted %s, %d key(s)\n", t.Path, t.Keys)
		}
	}
	if backup != "" {
		fmt.Fprintf(out, "wrote %s (backup: %s)\n", cfgPath, backup)
	}
}
