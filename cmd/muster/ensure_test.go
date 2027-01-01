package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// muster #1045: `muster principal ensure --from=<file>`.

// ensureConfig is an older install: supervisor predates remote-control and the
// kind, other holds an extra grant and a kind of its own, and relay speaks as a
// person. maxInputBytes is a number the rewrite must not reformat.
const ensureConfig = `{
  "maxInputBytes": 1000000,
  "principals": [
    {"name": "supervisor", "token": "tok-a", "grants": ["read", "send"]},
    {"name": "other", "token": "tok-b", "grants": ["read", "close"], "kind": "channel"},
    {"name": "relay", "token": "tok-c", "grants": ["read"], "humanRelayFor": ["u-1@issuer"]}
  ]
}
`

// needsBody is the file a client's newer installer would ship.
func needsBody(keys string) string {
	return `{
  "version": 1,
  "principals": [
    {"name": "supervisor", "kind": "service", "grants": ["read", "send", "remote-control"]},
    {"name": "other", "kind": "service", "grants": ["read"]},
    {"name": "relay", "grants": ["send"]},
    {"name": "absent", "kind": "channel", "grants": ["read"]}
  ],
  "trust": [` + jsonString(keys) + `]
}
`
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

type ensureRig struct {
	t     *testing.T
	dir   string
	cfg   string
	state string
	keys  string
}

func newEnsureRig(t *testing.T) *ensureRig {
	t.Helper()
	dir := t.TempDir()
	r := &ensureRig{t: t, dir: dir, cfg: filepath.Join(dir, "config.json"), state: t.TempDir()}
	if err := os.WriteFile(r.cfg, []byte(ensureConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	r.keys = writeEnsureKeyList(t, dir)
	return r
}

// writeEnsureKeyList writes a key list the way humanproof.ParseKeyList reads one.
func writeEnsureKeyList(t *testing.T, dir string) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	spki := append([]byte{0x30, 0x2a, 0x30, 0x05, 0x06, 0x03, 0x2b, 0x65, 0x70, 0x03, 0x21, 0x00}, pub...)
	raw, _ := json.Marshal(map[string]any{"v": 1, "keys": []map[string]string{{
		"alg": "ed25519", "publicKey": base64.RawURLEncoding.EncodeToString(spki)}}})
	p := filepath.Join(dir, "proof-keys.json")
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func (r *ensureRig) writeNeeds(name, body string) string {
	r.t.Helper()
	p := filepath.Join(r.dir, name)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		r.t.Fatal(err)
	}
	return p
}

// run drives applyEnsure with a fixed clock, so a backup name is predictable and
// no test waits for anything.
func (r *ensureRig) run(from string, dryRun, asJSON bool) (string, error) {
	r.t.Helper()
	var out bytes.Buffer
	err := applyEnsure(ensureEdit{
		cfgPath: r.cfg, from: from, dryRun: dryRun, asJSON: asJSON, stateDir: r.state,
		now: time.Date(2027, 1, 1, 8, 0, 0, 0, time.UTC),
	}, &out)
	return out.String(), err
}

func (r *ensureRig) read() []byte {
	r.t.Helper()
	raw, err := os.ReadFile(r.cfg)
	if err != nil {
		r.t.Fatal(err)
	}
	return raw
}

func (r *ensureRig) backups() []string {
	r.t.Helper()
	m, err := filepath.Glob(r.cfg + ".*.bak*")
	if err != nil {
		r.t.Fatal(err)
	}
	return m
}

func ensureGrants(t *testing.T, cfg, name string) []string {
	t.Helper()
	c, err := loadConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range c.Principals {
		if p.Name == name {
			return p.Grants
		}
	}
	t.Fatalf("no principal %q in %s", name, cfg)
	return nil
}

func ensureKind(t *testing.T, cfg, name string) string {
	t.Helper()
	c, err := loadConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range c.Principals {
		if p.Name == name {
			return p.Kind
		}
	}
	t.Fatalf("no principal %q in %s", name, cfg)
	return ""
}

func ensureTrust(t *testing.T, cfg string) []string {
	t.Helper()
	c, err := loadConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if c.HumanProof == nil {
		return nil
	}
	return c.HumanProof.Trust
}

func decodeEnsure(t *testing.T, raw string) ensureReport {
	t.Helper()
	var rep ensureReport
	if err := json.Unmarshal([]byte(raw), &rep); err != nil {
		t.Fatalf("not the --json report: %v\n%s", err, raw)
	}
	return rep
}

// The done-when: an older config gains the missing grants, the kind and the key
// list in one write, with one backup of the original bytes, leaving every other
// principal and every other setting alone.
func TestPrincipalEnsureGainsGrantsKindAndKeyListInOneWrite(t *testing.T) {
	r := newEnsureRig(t)
	before := r.read()
	needs := r.writeNeeds("client.json", needsBody(r.keys))

	out, err := r.run(needs, false, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`added grants remote-control to principal "supervisor"`,
		`set kind "service" on principal "supervisor"`,
		`skipped principal "absent": not in the config`,
		`kept kind "channel" on principal "other" (the file asks "service")`,
		`skipped principal "relay": it lists humanRelayFor; not changed`,
		"trusted " + r.keys,
		"backup:",
		"restart needed",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}

	if got := strings.Join(ensureGrants(t, r.cfg, "supervisor"), ","); got != "read,send,remote-control" {
		t.Errorf("supervisor grants = %s", got)
	}
	if got := ensureKind(t, r.cfg, "supervisor"); got != "service" {
		t.Errorf("supervisor kind = %q", got)
	}
	// Extra grants stay, and a different kind already there is kept.
	if got := strings.Join(ensureGrants(t, r.cfg, "other"), ","); got != "read,close" {
		t.Errorf("other grants = %s", got)
	}
	if got := ensureKind(t, r.cfg, "other"); got != "channel" {
		t.Errorf("other kind = %q", got)
	}
	// A principal that names humanRelayFor is not touched at all.
	if got := strings.Join(ensureGrants(t, r.cfg, "relay"), ","); got != "read" {
		t.Errorf("relay grants changed: %s", got)
	}
	if got := ensureTrust(t, r.cfg); len(got) != 1 || got[0] != r.keys {
		t.Errorf("trust = %v, want [%s]", got, r.keys)
	}

	// One write, one dated backup of the bytes that were there.
	backups := r.backups()
	if len(backups) != 1 {
		t.Fatalf("%d backups, want 1: %v", len(backups), backups)
	}
	if got, _ := os.ReadFile(backups[0]); !bytes.Equal(got, before) {
		t.Errorf("the backup is not the original bytes:\n%s", got)
	}
	// A setting the command was not asked about is not reformatted.
	if !strings.Contains(string(r.read()), `"maxInputBytes": 1000000`) {
		t.Errorf("a number was reformatted:\n%s", r.read())
	}
}

// A second run has nothing to add, writes nothing and starts no backup.
func TestPrincipalEnsureSecondRunWritesNothing(t *testing.T) {
	r := newEnsureRig(t)
	needs := r.writeNeeds("client.json", needsBody(r.keys))
	if _, err := r.run(needs, false, false); err != nil {
		t.Fatal(err)
	}
	written, backups := r.read(), len(r.backups())

	out, err := r.run(needs, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "no change") || !strings.Contains(out, "no restart needed") {
		t.Errorf("second run:\n%s", out)
	}
	if !bytes.Equal(written, r.read()) || len(r.backups()) != backups {
		t.Error("a second run changed something")
	}
}

// An absent principal, and a principal this command may not change, are
// reported even when the run writes nothing: that report is its whole answer.
func TestPrincipalEnsureReportsSkipsEvenWhenNothingIsWritten(t *testing.T) {
	r := newEnsureRig(t)
	needs := r.writeNeeds("client.json", `{
  "version": 1,
  "principals": [
    {"name": "absent", "kind": "channel", "grants": ["read"]},
    {"name": "relay", "kind": "service", "grants": ["send"]}
  ]
}
`)
	before := r.read()

	out, err := r.run(needs, false, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`skipped principal "absent": not in the config`,
		`skipped principal "relay": it lists humanRelayFor; not changed`,
		"no change",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if !bytes.Equal(before, r.read()) || len(r.backups()) != 0 {
		t.Error("a run with nothing to add wrote something")
	}
}

// --dry-run writes nothing, byte for byte, and starts no backup.
func TestPrincipalEnsureDryRunLeavesTheFileAlone(t *testing.T) {
	r := newEnsureRig(t)
	before := r.read()
	needs := r.writeNeeds("client.json", needsBody(r.keys))

	out, err := r.run(needs, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, r.read()) || len(r.backups()) != 0 {
		t.Error("a dry run wrote something")
	}
	for _, want := range []string{"dry run: nothing written", "a restart would be needed", "added grants remote-control"} {
		if !strings.Contains(out, want) {
			t.Errorf("dry-run output lacks %q:\n%s", want, out)
		}
	}
}

// An absent principal and a kept kind are facts the installer needs, so --json
// carries them.
func TestPrincipalEnsureJSONCarriesTheSameFacts(t *testing.T) {
	r := newEnsureRig(t)
	needs := r.writeNeeds("client.json", needsBody(r.keys))

	out, err := r.run(needs, false, true)
	if err != nil {
		t.Fatal(err)
	}
	rep := decodeEnsure(t, out)
	if rep.From != needs || rep.DryRun || !rep.Changed || !rep.Written || !rep.RestartNeeded || rep.Backup == "" {
		t.Errorf("report = %+v", rep)
	}

	byName := map[string]ensurePrincipalReport{}
	for _, p := range rep.Principals {
		byName[p.Name] = p
	}
	if p := byName["supervisor"]; p.Status != "updated" || strings.Join(p.GrantsAdded, ",") != "remote-control" ||
		p.Kind != "service" || p.KindAction != "set" {
		t.Errorf("supervisor = %+v", p)
	}
	if p := byName["absent"]; p.Status != "skipped" || p.Reason != "not in the config" {
		t.Errorf("absent = %+v", p)
	}
	if p := byName["other"]; p.Status != "unchanged" || p.KindAction != "kept" || p.KindKept != "channel" ||
		len(p.GrantsAdded) != 0 {
		t.Errorf("other = %+v", p)
	}
	if p := byName["relay"]; p.Status != "skipped" || !strings.Contains(p.Reason, "humanRelayFor") {
		t.Errorf("relay = %+v", p)
	}
	if len(rep.Trust) != 1 || rep.Trust[0].Path != r.keys || rep.Trust[0].Status != "added" || rep.Trust[0].Keys != 1 {
		t.Errorf("trust = %+v", rep.Trust)
	}
}

// human-relay in the needs file is refused: the operator's --allow-human-relay
// is the only route, and nothing is written.
func TestPrincipalEnsureRefusesHumanRelayInTheFile(t *testing.T) {
	r := newEnsureRig(t)
	before := r.read()
	needs := r.writeNeeds("client.json", `{
  "version": 1,
  "principals": [{"name": "supervisor", "grants": ["human-relay"]}]
}
`)

	_, err := r.run(needs, false, false)
	if err == nil || !strings.Contains(err.Error(), "human-relay") {
		t.Fatalf("err = %v", err)
	}
	if !bytes.Equal(before, r.read()) || len(r.backups()) != 0 {
		t.Error("a refusal wrote something")
	}
}

// An unknown grant is refused before the config is touched, even when the same
// file also asks for a key list and a grant the config is missing.
func TestPrincipalEnsureRefusesAnUnknownGrantBeforeWriting(t *testing.T) {
	r := newEnsureRig(t)
	before := r.read()
	needs := r.writeNeeds("client.json", `{
  "version": 1,
  "principals": [{"name": "supervisor", "grants": ["read", "no-such-grant"]}],
  "trust": [`+jsonString(r.keys)+`]
}
`)

	_, err := r.run(needs, false, false)
	if err == nil || !strings.Contains(err.Error(), "unknown grant") {
		t.Fatalf("err = %v", err)
	}
	if !bytes.Equal(before, r.read()) || len(r.backups()) != 0 {
		t.Error("a refusal wrote something")
	}
	if got := ensureTrust(t, r.cfg); got != nil {
		t.Errorf("the key list was written on a refused run: %v", got)
	}
}

func TestPrincipalEnsureRefusesABadNeedsFile(t *testing.T) {
	noKeys := filepath.Join(t.TempDir(), "empty.json")
	if err := os.WriteFile(noKeys, []byte(`{"v":1,"keys":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"no version":       `{"principals": []}`,
		"a later version":  `{"version": 2, "principals": []}`,
		"an unknown field": `{"version": 1, "principals": [], "bogus": true}`,
		"a duplicate name": `{"version": 1, "principals": [{"name": "a"}, {"name": "a"}]}`,
		"a bad kind":       `{"version": 1, "principals": [{"name": "a", "kind": "person"}]}`,
		"a nameless entry": `{"version": 1, "principals": [{"grants": ["read"]}]}`,
		"a relative list":  `{"version": 1, "principals": [], "trust": ["proof-keys.json"]}`,
		"an empty list":    `{"version": 1, "principals": [], "trust": [` + jsonString(noKeys) + `]}`,
		"not JSON":         `hello`,
	} {
		t.Run(name, func(t *testing.T) {
			r := newEnsureRig(t)
			before := r.read()
			needs := r.writeNeeds("bad.json", body)
			if _, err := r.run(needs, false, false); err == nil {
				t.Fatal("accepted")
			}
			if !bytes.Equal(before, r.read()) || len(r.backups()) != 0 {
				t.Error("a refusal wrote something")
			}
		})
	}
}

func TestPrincipalEnsureUsage(t *testing.T) {
	// --from is required, and it is refused before any config is read.
	if err := runPrincipalEnsure(nil, io.Discard); err == nil || !isUsage(err) {
		t.Errorf("no --from: %v", err)
	}
	if err := runPrincipalEnsure([]string{"--from=a.json", "extra"}, io.Discard); err == nil || !isUsage(err) {
		t.Errorf("a positional argument: %v", err)
	}
	t.Setenv("FLEET_CONFIG", "")
	if err := runPrincipalEnsure([]string{"--from=a.json"}, io.Discard); err == nil || !strings.Contains(err.Error(), "no config") {
		t.Errorf("no config: %v", err)
	}
}

// The dispatcher takes the subverb, and the registry's help names the file.
func TestPrincipalEnsureIsRegistered(t *testing.T) {
	v, ok := findVerb("principal ensure")
	if !ok {
		t.Fatal("principal ensure is not in the registry")
	}
	if verbFlagSet(v, &cliFlags{}).Lookup("from") == nil || verbFlagSet(v, &cliFlags{}).Lookup("dry-run") == nil {
		t.Error("the verb does not declare --from and --dry-run")
	}
	out := groupHelp(cliGroup{name: "principal", summary: "enrol, list, re-grant or bring clients up to date"})
	if !strings.Contains(out, "principal ensure") {
		t.Errorf("the group help does not name the verb:\n%s", out)
	}
}
