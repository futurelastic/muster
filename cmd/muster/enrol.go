package main

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/futurelastic/muster/internal/peerkey"
	"github.com/futurelastic/muster/internal/privfs"
	"github.com/futurelastic/muster/internal/service"
)

// Enrolment: giving a client a principal without hand-editing JSON.
//
// # Why this exists
//
// The service is emphatic that there is no unauthenticated mode — not on
// loopback, not in development — and §6's per-verb grants only mean anything
// when a caller has an identity of its own. That is right, and it left the
// enrolment path as "ask the operator to add you to the principal table",
// which is not a path at all.
//
// What that produced in practice, on a two-machine fleet in one evening:
//
//   - every principal created by hand-editing JSON, four times;
//   - a token minted with an ad-hoc one-liner each time;
//   - a grant typed that the config loader did not know, which made the
//     service refuse to start — fail-closed, correct, and two minutes of
//     downtime for a config an operator had every reason to think was valid;
//   - and an asymmetry nobody noticed until it was looked for: one machine had
//     a read-only principal for a client, the other did not, so the nearest
//     token on that host carried create, send, close and rename.
//
// That last one is the whole argument. **When enrolment is manual, the path of
// least resistance is reusing a credential that already exists** — and the
// credential lying around is rarely the one with the right grants. A client
// with no route to a principal does not stay unauthorized; it routes around
// the service, and the fleet quietly returns to one shared secret.
//
// # What this deliberately is not
//
// Not a registration API. A client cannot enrol itself: in a statically
// configured fleet (§7.2) the operator is the authority, and an endpoint that
// mints credentials on request would need an approval flow that nobody wants
// to build or operate. This is the operator's tool, made safe and quick.
//
// It validates grants BEFORE writing, using the same list the service loads
// with, so the failure that took the service down cannot be typed here at all.

func grantNames() []string {
	all := service.Grants()
	out := make([]string, 0, len(all))
	for _, g := range all {
		out = append(out, string(g))
	}
	sort.Strings(out)
	return out
}

// runPrincipal handles `muster principal ...` and reports whether it
// consumed the invocation.
func runPrincipal(args []string) (handled bool, err error) {
	if len(args) == 0 || args[0] != "principal" {
		return false, nil
	}
	path, rest, done, err := groupArgs("principal", args[1:], os.Stdout)
	if done || err != nil {
		return true, err
	}
	switch path {
	case "principal grant", "principal revoke":
		return true, runGrantEdit(path == "principal revoke", rest, os.Stdout)
	case "principal ensure":
		return true, runPrincipalEnsure(rest, os.Stdout)
	}
	p, done, err := parseVerb(path, rest, os.Stdout)
	if done || err != nil {
		return true, err
	}
	cfgPath := p.Config
	if cfgPath == "" {
		cfgPath = os.Getenv("FLEET_CONFIG")
	}
	if path == "principal list" {
		err = noArgs(path, p.pos)
	} else if len(p.pos) != 1 {
		err = badUsage(path, "name one principal")
	}
	if err != nil {
		return true, err
	}
	if cfgPath == "" {
		return true, errors.New("no config: set FLEET_CONFIG or pass --config=PATH")
	}
	if path == "principal list" {
		return true, listPrincipals(cfgPath, p.JSON, os.Stdout)
	}
	if p.PublicKey != "" {
		if p.TokenFile != "" {
			return true, badUsage(path, "--public-key and --token-file are exclusive: a principal that signs has no token")
		}
		return true, addKeyPrincipal(cfgPath, p.pos[0], p.Grants, p.PublicKey)
	}
	return true, addPrincipal(cfgPath, p.pos[0], p.Grants, p.TokenFile)
}

// principalEntry is one row of `muster principal list --json`. A token is
// never part of it.
type principalEntry struct {
	Name        string   `json:"name"`
	Auth        string   `json:"auth"` // "token" or "key"
	Fingerprint string   `json:"fingerprint,omitempty"`
	Grants      []string `json:"grants"`
	Scope       string   `json:"scope,omitempty"`
}

func listPrincipals(cfgPath string, asJSON bool, out io.Writer) error {
	c, err := loadConfig(cfgPath)
	if err != nil {
		return err
	}
	// Tokens are never printed. An operator asking "who can do what" is
	// not asking to have every secret on the machine echoed into a
	// terminal, a screen share, or a scrollback buffer.
	entries := []principalEntry{}
	for _, p := range c.Principals {
		e := principalEntry{Name: p.Name, Auth: "token", Grants: append([]string{}, p.Grants...), Scope: p.Scope}
		if p.PublicKey != "" {
			e.Auth = "key"
			if k, err := peerkey.ParsePublicKey(p.PublicKey); err == nil {
				e.Fingerprint = peerkey.Fingerprint(k)
			}
		}
		entries = append(entries, e)
	}
	if asJSON {
		return writeJSON(out, map[string]any{"principals": entries})
	}
	for _, e := range entries {
		kind := strings.TrimSpace(e.Auth + " " + e.Fingerprint)
		line := fmt.Sprintf("%-20s %-24s %s", e.Name, kind, strings.Join(e.Grants, ","))
		if e.Scope == string(service.ScopeLocal) {
			line += "  [scope local: this machine only]"
		}
		fmt.Fprintln(out, line)
	}
	return nil
}

func addPrincipal(cfgPath, name, grantList, tokenFile string) error {
	// Read the status before the write: it names the content the service refused,
	// and the edit about to be written changes that content.
	rawBefore, _ := os.ReadFile(cfgPath)
	line := reloadAppliedLine(os.Getenv("FLEET_STATE_DIR"), rawBefore)
	grants, tokenFile, err := enrolPrincipal(cfgPath, name, grantList, tokenFile)
	if err != nil {
		return err
	}
	fmt.Printf("added principal %q with grants %s\n", name, strings.Join(grants, ","))
	fmt.Printf("token written to %s (%s)\n", tokenFile, privfs.Label)
	fmt.Print(line)
	return nil
}

// enrolPrincipal is addPrincipal without the report: it validates, mints,
// writes the token file and then the table, and returns what it wrote. The
// service installer enrols its supervisor through it and says its own thing.
func enrolPrincipal(cfgPath, name, grantList, tokenFile string) (grants []string, tokenPath string, err error) {
	if strings.TrimSpace(name) == "" {
		return nil, "", errors.New("a principal needs a name")
	}
	if strings.TrimSpace(grantList) == "" {
		// Silence is not "read-only". §6's default is denied, and a principal
		// created with no grants can do nothing — which is more likely a
		// forgotten flag than an intent, so say so rather than create it.
		return nil, "", errors.New("--grants is required (a principal with none can do nothing); " +
			"available: " + strings.Join(grantNames(), ", "))
	}

	for _, g := range strings.Split(grantList, ",") {
		g = strings.TrimSpace(g)
		if g == "" {
			continue
		}
		// Validated HERE, against the same list the service loads with. The
		// alternative is what happened once already: an unknown grant written
		// to disk, discovered only when the service refused to start.
		if !service.ValidGrant(service.Grant(g)) {
			return nil, "", fmt.Errorf("unknown grant %q; available: %s", g, strings.Join(grantNames(), ", "))
		}
		grants = append(grants, g)
	}

	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return nil, "", fmt.Errorf("reading %s: %w", cfgPath, err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, "", fmt.Errorf("%s is not valid JSON, refusing to rewrite it: %w", cfgPath, err)
	}
	list, _ := doc["principals"].([]any)
	for _, entry := range list {
		if m, ok := entry.(map[string]any); ok && m["name"] == name {
			return nil, "", fmt.Errorf("principal %q already exists; use `muster principal grant|revoke` to change its grants", name)
		}
	}

	token, err := mintToken()
	if err != nil {
		return nil, "", err
	}
	doc["principals"] = append(list, map[string]any{
		"name": name, "token": token, "grants": grants,
	})

	if tokenFile == "" {
		tokenFile = filepath.Join(filepath.Dir(cfgPath), name+".token")
	}
	// The token file first: a config naming a principal whose token nobody has
	// is worse than a token file with no principal, because the first looks
	// finished.
	if err := privfs.WriteFile(tokenFile, []byte(token+"\n")); err != nil {
		return nil, "", fmt.Errorf("writing %s: %w", tokenFile, err)
	}
	if err := writeJSONAtomic(cfgPath, doc); err != nil {
		return nil, "", fmt.Errorf("writing %s: %w", cfgPath, err)
	}

	return grants, tokenFile, nil
}

// addKeyPrincipal enrols a principal that authenticates by signing (muster
// #350): the operator is handed the other machine's PUBLIC key, there is no
// secret to mint or file to write, and nothing to protect on this side.
func addKeyPrincipal(cfgPath, name, grantList, publicKey string) error {
	if strings.TrimSpace(name) == "" {
		return errors.New("a principal needs a name")
	}
	if strings.TrimSpace(grantList) == "" {
		return errors.New("--grants is required (a principal with none can do nothing); " +
			"available: " + strings.Join(grantNames(), ", "))
	}
	key, err := peerkey.ParsePublicKey(publicKey)
	if err != nil {
		return fmt.Errorf("--public-key: %w", err)
	}
	var grants []string
	for _, g := range strings.Split(grantList, ",") {
		g = strings.TrimSpace(g)
		if g == "" {
			continue
		}
		if !service.ValidGrant(service.Grant(g)) {
			return fmt.Errorf("unknown grant %q; available: %s", g, strings.Join(grantNames(), ", "))
		}
		grants = append(grants, g)
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return fmt.Errorf("reading %s: %w", cfgPath, err)
	}
	line := reloadAppliedLine(os.Getenv("FLEET_STATE_DIR"), raw)
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("%s is not valid JSON, refusing to rewrite it: %w", cfgPath, err)
	}
	list, _ := doc["principals"].([]any)
	for _, entry := range list {
		if m, ok := entry.(map[string]any); ok && m["name"] == name {
			return fmt.Errorf("principal %q already exists; use `muster principal grant|revoke` to change its grants", name)
		}
	}
	doc["principals"] = append(list, map[string]any{
		"name": name, "publicKey": peerkey.FormatPublicKey(key), "grants": grants,
	})
	if err := writeJSONAtomic(cfgPath, doc); err != nil {
		return fmt.Errorf("writing %s: %w", cfgPath, err)
	}
	fmt.Printf("added principal %q (key %s) with grants %s\n", name, peerkey.Fingerprint(key), strings.Join(grants, ","))
	fmt.Print(line)
	return nil
}

// mintToken produces a bearer credential.
//
// crypto/rand, because a token minted from a predictable source is not a
// secret, and "it is only a local fleet" is exactly the reasoning that puts a
// guessable credential on a service that can start processes.
func mintToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("minting a token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// writeJSONAtomic replaces a config without a window in which it is truncated.
//
// Same discipline as the state store: a half-written principal table parses as
// authoritative for whatever it happens to contain, and the service reads it at
// startup — which is the least convenient moment to discover it.
func writeJSONAtomic(path string, doc any) error {
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, '\n')
	tmp, err := privfs.CreateTemp(filepath.Dir(path), ".config.*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(out); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
