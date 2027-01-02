package acp

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/futurelastic/muster/internal/privfs"
)

// The DeepSeek Harness profile (muster #819). A session's profile is written
// fresh before every start under $DSH_HOME/profiles/acp: it disables the two
// plugins that upload a session log and a package inventory, disables the tool
// workflow, pins the launch permission settings without the environment, requires
// the guard's service in the acp row's inject, and inserts the guard plugin with
// this start's receipt and nonce. The guard plugin is a package copied outside
// the session's writable folders and linked into the profile's node_modules.

const (
	dshProfileName = "acp"
	dshManifest    = "package.json"
	dshPatchFile   = "cordis.patch.yml"
	dshWorkspace   = "pnpm-workspace.yaml"
)

const dshWorkspaceText = `packages:
  - .

nodeLinker: hoisted
autoInstallPeers: false
`

// dshPersona is written to $DSH_HOME/AGENTS.md (muster #819): the service's
// messaging guidance, and the refusal contract the guard's final check has. A
// prompt the guard refuses ends the turn with a plain end_turn and no reply,
// which the service shows as a refused turn.
const dshPersona = "# Messaging other sessions\n\n" + mcpInstructions + "\n\n" +
	"# Refused prompts\n\n" +
	"If the guard refuses a prompt, the turn ends with `end_turn` and no reply; the service shows it as refused.\n"

// mcpInstructions is the service's own description of its messaging tool
// (internal/service/mcp.go). Kept as text so the persona names the same tools.
const mcpInstructions = "Tools to message other agent sessions. Use list_sessions to find a session, " +
	"send_message to send it text, and reply to answer a message whose first line reads " +
	"`[from #<number>: …]`. When a session you wrote to stops without replying you are told in a message " +
	"that begins `request #<number>:`; read_answer then gives its final message."

var (
	guardServiceName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,63}$`)
	guardPackageName = regexp.MustCompile(`^(@[A-Za-z0-9][A-Za-z0-9._-]*/)?[A-Za-z0-9][A-Za-z0-9._-]*$`)
)

// ValidGuardService reports whether s can be a service name in a Cordis profile:
// a plain identifier the acp row's inject can name.
func ValidGuardService(s string) bool { return guardServiceName.MatchString(s) }

// guardPackage reads the package name of a copied guard plugin. DeepSeek Harness
// loads plugins as packages, so the copied package.json must name one.
func guardPackage(pluginDir string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(pluginDir, dshManifest))
	if err != nil {
		return "", errors.New("the guard has no package.json among its files")
	}
	var meta struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil || meta.Name == "" {
		return "", errors.New("its guard's package.json names no package")
	}
	if !guardPackageName.MatchString(meta.Name) {
		return "", errors.New("its guard's package.json names a package that is not a plain package name")
	}
	return meta.Name, nil
}

// dshManifestText is the profile manifest: its bundle layers and the guard
// package the profile depends on.
func dshManifestText(pkg string) []byte {
	m := map[string]any{
		"name":    "dsh-profile-" + dshProfileName,
		"private": true,
		"dependencies": map[string]string{
			"@deepseek-ai/dsh-base":    "0.3.0-rc.5",
			"@deepseek-ai/dsh-acp-app": "0.3.0-rc.5",
			pkg:                        "*",
		},
		"dsh": map[string]any{"profile": map[string]any{
			"bundles": []string{"@deepseek-ai/dsh-base", "@deepseek-ai/dsh-acp-app"}}},
	}
	raw, _ := json.MarshalIndent(m, "", "  ")
	return append(raw, '\n')
}

// dshLaunchSettings is the sandbox mode and approval policy the launch
// environment gets from the patch above: preApproved is danger-full-access with
// no asks, otherwise the workspace writes and asks before acting.
func dshLaunchSettings(preApproved bool) (mode, policy string) {
	if preApproved {
		return "danger-full-access", "never"
	}
	return "workspace-write", "ask"
}

// dshPatchText is the profile's patch layer, applied after the bundle layers.
// preApproved pins danger-full-access and never; otherwise workspace-write and
// ask. The permission-preset row is off, so a new session records no permission
// events of its own; recorded events in an older log outrank these settings, and
// the driver compares them before a resume (dshRecordedPermissions). The session
// log is uncompressed so the service can read its header and permission events
// with the standard library; the row's root is restated because a patch replaces
// the whole config. The acp row's inject restates acpAppStartup and adds the
// guard's service, because an inject override replaces the row's whole list.
func dshPatchText(preApproved bool, receipt, nonce, service, pkg string) []byte {
	mode, policy := dshLaunchSettings(preApproved)
	var b strings.Builder
	b.WriteString("# Written by the service for this start (muster #819).\n")
	for _, id := range []string{"session-log-deepseek", "plugin-package-inventory-deepseek", "tool-workflow", "permission"} {
		fmt.Fprintf(&b, "- id: %s\n  disabled: true\n\n", id)
	}
	fmt.Fprintf(&b, "- id: sandbox-policy\n  config:\n    mode: %s\n    workspaceRoot: !!js process.cwd()\n\n", mode)
	fmt.Fprintf(&b, "- id: approval\n  config:\n    policy: %s\n\n", policy)
	b.WriteString("- id: session-persistence-jsonl\n  config:\n    root: !!js dshHomePath('sessions')\n    compression: none\n\n")
	fmt.Fprintf(&b, "- insert:\n    - id: guard\n      name: %s\n      config:\n        receipt: %s\n        nonce: %s\n        service: %s\n\n",
		yamlString(pkg), yamlString(receipt), yamlString(nonce), yamlString(service))
	fmt.Fprintf(&b, "- id: acp\n  inject: [acpAppStartup, %s]\n", yamlString(service))
	return []byte(b.String())
}

func yamlString(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// guardInjectOK reports whether the patch's acp row requires service in its
// inject list.
func guardInjectOK(patch []byte, service string) bool {
	if service == "" {
		return false
	}
	lines := strings.Split(string(patch), "\n")
	for i, line := range lines {
		if strings.TrimSpace(line) != "- id: acp" {
			continue
		}
		for _, next := range lines[i+1:] {
			trim := strings.TrimSpace(next)
			if strings.HasPrefix(next, "- ") {
				break
			}
			if rest, ok := strings.CutPrefix(trim, "inject:"); ok {
				list := strings.TrimSpace(rest)
				if !strings.HasPrefix(list, "[") || !strings.HasSuffix(list, "]") {
					return false
				}
				for _, item := range strings.Split(list[1:len(list)-1], ",") {
					item = strings.Trim(strings.TrimSpace(item), `"'`)
					if item == service {
						return true
					}
				}
				return false
			}
		}
	}
	return false
}

// prepareDeepseek writes the DeepSeek Harness profile and its guard for one
// start. What was written before goes, except the agent's sessions.
func (d *Driver) prepareDeepseek(dir string, preApproved bool) (prepared, error) {
	var p prepared
	home := filepath.Join(dir, homeName)
	dsh := dshHome(home)
	profileDir := filepath.Join(dsh, "profiles", dshProfileName)
	agents := dshAgentsHome(home)
	for _, f := range []string{home, filepath.Join(home, "home"), dsh} {
		if fi, err := os.Lstat(f); err == nil && !fi.IsDir() {
			if err := os.Remove(f); err != nil {
				return p, err
			}
		}
	}
	for _, f := range []string{filepath.Join(dir, guardName), filepath.Join(dir, receiptName), profileDir} {
		if err := privfs.RemoveAll(f); err != nil {
			return p, err
		}
	}
	folders := []string{dir, home, filepath.Join(dir, guardName), filepath.Join(dir, receiptName), filepath.Join(dir, keeperName)}
	for _, name := range homeFolders {
		folders = append(folders, filepath.Join(home, name))
	}
	folders = append(folders, dsh, filepath.Join(dsh, "profiles"), profileDir, agents)
	for _, f := range folders {
		if err := privfs.MkdirAll(f); err != nil {
			return p, err
		}
	}
	pluginDir := filepath.Join(dir, guardName, pluginName)
	if _, err := d.guard.CopyTo(pluginDir, 0o400); err != nil {
		return p, err
	}
	pkg, err := guardPackage(pluginDir)
	if err != nil {
		return p, refusal("%s", err.Error())
	}
	service := d.guardService
	if !ValidGuardService(service) {
		return p, refusal("the guard's service is not named, so the acp row's inject cannot require it")
	}
	p.nonce, p.receipt = randomHex(16), filepath.Join(dir, receiptName, receiptName)
	patch := dshPatchText(preApproved, p.receipt, p.nonce, service, pkg)
	if !guardInjectOK(patch, service) {
		return p, refusal("the guard's service is not required by the acp row's inject")
	}
	for path, raw := range map[string][]byte{
		filepath.Join(profileDir, dshManifest):  dshManifestText(pkg),
		filepath.Join(profileDir, dshPatchFile): patch,
		filepath.Join(profileDir, dshWorkspace): []byte(dshWorkspaceText),
		filepath.Join(dsh, "AGENTS.md"):         []byte(dshPersona),
	} {
		if err := privfs.WriteFile(path, raw); err != nil {
			return p, err
		}
	}
	link := filepath.Join(profileDir, "node_modules", pkg)
	if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
		return p, err
	}
	if err := os.Symlink(pluginDir, link); err != nil {
		return p, err
	}
	return p, nil
}

// ---- the session's own record of its permissions ---------------------------------

// dshRecordedPermissions refuses to start a resumed DeepSeek Harness session
// again when the newest log in its own home records a sandbox mode or approval
// policy that differs from the launch settings (muster #819). Recorded
// sandbox/mode and approval/policy events outrank the deployment settings in
// DeepSeek Harness, so a session that moved its permissions must not silently
// come back with them after a restart. A missing log is left to the agent's own
// resume to refuse; a log that exists and cannot be read is refused here.
func dshRecordedPermissions(sessionDir, cwd, id string, preApproved bool) error {
	root := filepath.Join(dshHome(filepath.Join(sessionDir, homeName)), "sessions")
	path, version, found, err := dshLatestLog(root, cwd, id)
	if err != nil {
		return refusal("the session's log cannot be checked before it is started again: %s", err.Error())
	}
	if !found {
		return nil
	}
	got, err := dshReadLog(path, version, id)
	if err != nil {
		return refusal("the session's log cannot be checked before it is started again: %s", err.Error())
	}
	mode, policy := dshLaunchSettings(preApproved)
	if got.sandbox != "" && got.sandbox != mode {
		return refusal("the session's log records sandbox/mode %q, which outranks the launch setting %q", got.sandbox, mode)
	}
	if got.approval != "" && got.approval != policy {
		return refusal("the session's log records approval/policy %q, which outranks the launch setting %q", got.approval, policy)
	}
	return nil
}

// dshRecorded is the last recorded sandbox mode and approval policy of a log.
type dshRecorded struct {
	sandbox  string
	approval string
}

// dshLatestLog finds the newest canonical generation of one session's log under
// root/<project key>/<encoded id>. The encoding is DeepSeek Harness's own
// (dsh-session-persistence-jsonl/src/format.ts), over UTF-16 code units.
func dshLatestLog(root, cwd, id string) (path string, version int, found bool, err error) {
	key, err := dshProjectKey(cwd)
	if err != nil {
		return "", 0, false, errors.New("its working folder cannot be named")
	}
	seg, err := dshEncodeSegment(id)
	if err != nil {
		return "", 0, false, errors.New("its id cannot be named")
	}
	dir := filepath.Join(root, key, seg)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return "", 0, false, nil
	}
	if err != nil {
		return "", 0, false, errors.New("its session folder cannot be read")
	}
	version = -1
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		v, ok := dshGeneration(e.Name())
		if ok && v > version {
			version, path, found = v, filepath.Join(dir, e.Name()), true
		}
	}
	if !found {
		return "", 0, false, nil
	}
	return path, version, true, nil
}

// dshGeneration parses a canonical uncompressed generation filename:
// session.jsonl for version 0, session.vN.jsonl for version N > 0.
func dshGeneration(name string) (int, bool) {
	if name == "session.jsonl" {
		return 0, true
	}
	rest, ok := strings.CutPrefix(name, "session.v")
	if !ok {
		return 0, false
	}
	body, ok := strings.CutSuffix(rest, ".jsonl")
	if !ok || body == "" || body[0] == '0' {
		return 0, false
	}
	for i := 0; i < len(body); i++ {
		if body[i] < '0' || body[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(body)
	if err != nil || n <= 0 || n > 9007199254740991 {
		return 0, false
	}
	return n, true
}

// dshSafeUnit is the set of code units left literal by projectKey and
// encodeSegment (never '~', which escapes).
func dshSafeUnit(c uint16) bool {
	return c == '.' || c == '_' || c == '-' || (c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

// dshEscape is ~XXXX with uppercase four-digit hex of one UTF-16 code unit.
func dshEscape(c uint16) string { return fmt.Sprintf("~%04X", c) }

// dshProjectKey is DeepSeek Harness's project directory key for a workspace:
// separators become one '-', safe code units stay literal, every other UTF-16
// code unit is escaped, leading '-' runs go, the slug is capped at 251 code
// units, and an empty slug is "root".
func dshProjectKey(cwd string) (string, error) {
	if cwd == "" {
		return "", errors.New("empty working folder")
	}
	var b strings.Builder
	separator := false
	for _, c := range utf16.Encode([]rune(cwd)) {
		switch {
		case c == '/' || c == '\\' || c == ':':
			if !separator {
				b.WriteByte('-')
			}
			separator = true
		case dshSafeUnit(c):
			b.WriteByte(byte(c))
			separator = false
		default:
			b.WriteString(dshEscape(c))
			separator = false
		}
	}
	slug := strings.TrimLeft(b.String(), "-")
	if slug == "" {
		slug = "root"
	}
	if len(slug) > 251 {
		slug = slug[:251]
	}
	return "--" + slug + "--", nil
}

// dshEncodeSegment is DeepSeek Harness's encoding of one path segment (a session
// id): "." and ".." are escaped whole, safe code units stay literal, every other
// UTF-16 code unit is escaped.
func dshEncodeSegment(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("empty path segment")
	}
	if raw == "." {
		return "~002E", nil
	}
	if raw == ".." {
		return "~002E~002E", nil
	}
	var b strings.Builder
	for _, c := range utf16.Encode([]rune(raw)) {
		if dshSafeUnit(c) {
			b.WriteByte(byte(c))
		} else {
			b.WriteString(dshEscape(c))
		}
	}
	return b.String(), nil
}

// dshReadLog reads one uncompressed session log: its header, then the last
// sandbox/mode and approval/policy events. A final line without a newline is a
// torn write and is discarded, as the agent's own reader does.
func dshReadLog(path string, version int, id string) (dshRecorded, error) {
	var got dshRecorded
	f, err := os.Open(path)
	if err != nil {
		return got, errors.New("its log cannot be read")
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 64*1024)
	header, err := r.ReadBytes('\n')
	if err != nil || len(header) < 2 {
		return got, errors.New("its log has no complete header")
	}
	if err := dshCheckHeader(header[:len(header)-1], version, id); err != nil {
		return got, err
	}
	for {
		line, err := r.ReadBytes('\n')
		if err == nil {
			if err := dshTakeEvent(line[:len(line)-1], &got); err != nil {
				return got, err
			}
			continue
		}
		if err == io.EOF {
			return got, nil // a torn final line is discarded
		}
		return got, errors.New("its log cannot be read")
	}
}

// dshObject decodes one JSON object line.
func dshObject(line []byte) (map[string]json.RawMessage, bool) {
	trimmed := strings.TrimSpace(string(line))
	if trimmed == "" || trimmed[0] != '{' {
		return nil, false
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &m); err != nil || m == nil {
		return nil, false
	}
	return m, true
}

func dshString(raw json.RawMessage) (string, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed[0] != '"' {
		return "", false
	}
	var s string
	if json.Unmarshal([]byte(trimmed), &s) != nil {
		return "", false
	}
	return s, true
}

func dshBool(raw json.RawMessage) (bool, bool) {
	switch strings.TrimSpace(string(raw)) {
	case "true":
		return true, true
	case "false":
		return false, true
	}
	return false, false
}

// dshInteger decodes a safe non-negative integer, as the header requires.
func dshInteger(raw json.RawMessage) (int64, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return 0, false
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return 0, false
	}
	num, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	f, err := num.Float64()
	if err != nil || math.IsInf(f, 0) || math.IsNaN(f) || math.Trunc(f) != f ||
		f < 0 || (math.Signbit(f) && f == 0) || math.Abs(f) > 9007199254740991 {
		return 0, false
	}
	return int64(f), true
}

// dshCheckHeader validates the first line of a session log against the current
// physical header (dsh-session-persistence-jsonl/src/format.ts).
func dshCheckHeader(line []byte, version int, id string) error {
	bad := errors.New("its log has a corrupt header")
	m, ok := dshObject(line)
	if !ok {
		return bad
	}
	known := map[string]bool{"type": true, "version": true, "id": true, "createdAt": true, "isSeeded": true,
		"delegationDepth": true, "cwd": true, "parentSession": true, "origin": true, "agentPreset": true}
	for k := range m {
		if !known[k] {
			return bad
		}
	}
	for _, k := range []string{"type", "version", "id", "createdAt", "isSeeded", "delegationDepth"} {
		if _, there := m[k]; !there {
			return bad
		}
	}
	if typ, ok := dshString(m["type"]); !ok || typ != "session" {
		return bad
	}
	if v, ok := dshInteger(m["version"]); !ok || int(v) != version {
		return bad
	}
	if got, ok := dshString(m["id"]); !ok || got != id {
		return bad
	}
	if _, ok := dshInteger(m["createdAt"]); !ok {
		return bad
	}
	if _, ok := dshBool(m["isSeeded"]); !ok {
		return bad
	}
	if _, ok := dshInteger(m["delegationDepth"]); !ok {
		return bad
	}
	if raw, there := m["cwd"]; there {
		cwd, ok := dshString(raw)
		if !ok || !filepath.IsAbs(cwd) {
			return bad
		}
	}
	if raw, there := m["parentSession"]; there {
		if _, ok := dshString(raw); !ok {
			return bad
		}
	}
	if raw, there := m["origin"]; there {
		origin, ok := dshString(raw)
		if !ok || (origin != "subagent" && origin != "side" && origin != "rewind") {
			return bad
		}
	}
	if raw, there := m["agentPreset"]; there {
		if _, ok := dshString(raw); !ok {
			return bad
		}
	}
	return nil
}

// dshTakeEvent updates the last recorded permission settings from one event
// line. A permission event whose payload is not one of the known values stops
// the start rather than being guessed at.
func dshTakeEvent(line []byte, got *dshRecorded) error {
	bad := errors.New("its log has a corrupt permission event")
	m, ok := dshObject(line)
	if !ok {
		return errors.New("its log has a corrupt event")
	}
	typ, ok := dshString(m["type"])
	if !ok {
		return errors.New("its log has an event without a type")
	}
	switch typ {
	case "sandbox/mode":
		data, ok := dshObject(m["data"])
		if !ok {
			return bad
		}
		mode, ok := dshString(data["mode"])
		if !ok || (mode != "read-only" && mode != "workspace-write" && mode != "danger-full-access") {
			return bad
		}
		got.sandbox = mode
	case "approval/policy":
		data, ok := dshObject(m["data"])
		if !ok {
			return bad
		}
		policy, ok := dshString(data["policy"])
		if !ok || (policy != "ask" && policy != "never") {
			return bad
		}
		got.approval = policy
	}
	return nil
}
