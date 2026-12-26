package opencode

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/privfs"
	"github.com/futurelastic/muster/internal/sandbox"
)

// Operator plugins (muster #631).
//
// A runtime plugin is code the runtime runs inside itself, with a say over every
// tool call. An agent that needs one — a guard that denies what it must never do —
// cannot bring it: only the machine's operator says which files may be loaded, in
// `opencode.plugins` of the file FLEET_CONFIG names, and a definition only NAMES
// one (`agentSpec.plugins`). A plugin no definition names is loaded by no session.
//
// The point of naming a guard is that the session is under it, so every doubt
// refuses the start rather than start without it:
//
//   - a name the operator has not configured;
//   - a bypass session (the runtime's configuration is then started with the
//     project's configuration disabled on 2.x, or with --pure on 1.x, and
//     neither keeps the plugin in). The pre-approved mode that keeps it is
//     `auto` (muster #656, permission.go), which in turn is refused without
//     one;
//   - a sandbox that allows loopback only on 1.x (the runtime cannot fetch the
//     package its plugins are built against);
//   - on 2.x, a plugin the runtime does not list active, or lists failed: a 1.x
//     plugin has to be rewritten as a 2.x one, and its setup must end;
//   - a file that cannot be read, or one this session could replace: a guard the
//     guarded session can rewrite is not one;
//   - a plugin that did not report that it loaded.
//
// The session is given a COPY, taken at every start into its own directory, so no
// read grant is added to a sandbox and a relaunch takes the operator's file as it
// then stands. On 1.x the configuration lists a small loader written by this
// driver, which imports the copy, calls its one exported function and writes a
// receipt carrying this start's nonce: the runtime does not say whether a plugin
// loaded, the receipt does. It also says whether the hooks that function returned
// include the one that runs before a tool call, which an `auto` session requires
// of at least one of its plugins (muster #656). On 2.x the copy is a directory of
// its own under `plugins`, and the runtime's own plugin list is the receipt: the
// start holds until it lists every named directory active (muster #781). That
// list does not say what a plugin registered, so for an `auto` session the
// directory's entry file is one written by this driver, which imports the copy
// and writes the same receipt a 1.x loader does (autoguard2x.go, muster #798).
//
// What this is not: a boundary against the project the session works in — on 1.x
// the project's own plugins load too (muster #692); on 2.x a policy denies them
// for a session that names one — nor against a session set on defeating it: it
// can write its own directory, where the copy (and on 1.x, the loader) is.

// operatorPluginMaxBytes bounds a plugin file. A plugin is one hand-written or
// bundled module; this is far past either, and keeps a wrong path (a log, a disk
// image) from being read into memory and copied into every session.
const operatorPluginMaxBytes = 1 << 20

var operatorPluginExtensions = map[string]bool{".js": true, ".mjs": true, ".ts": true}

const (
	pluginsDirName  = "plugins"         // under the session's agentspec directory
	pluginsReceipts = "plugin-receipts" // the same
)

// How long a start waits, once the runtime has answered for the session's agents,
// for a plugin's receipt. The runtime loads plugins before it answers, so this is
// slack for a slow disk and not the time a plugin is given.
const (
	pluginReceiptWait  = 3 * time.Second
	pluginReceiptPause = 50 * time.Millisecond
)

type operatorPlugin struct{ name, path string }

// OperatorPlugins are the operator's plugin files by name, parsed and checked. The
// zero value is "none".
type OperatorPlugins struct {
	plugins []operatorPlugin // sorted by name
}

// Len is how many plugins are defined.
func (o OperatorPlugins) Len() int { return len(o.plugins) }

func (o OperatorPlugins) lookup(name string) (operatorPlugin, bool) {
	for _, p := range o.plugins {
		if p.name == name {
			return p, true
		}
	}
	return operatorPlugin{}, false
}

// ParseOperatorPlugins reads the `opencode.plugins` object of the config file: a
// name for each plugin file, by absolute path. It is called at start, by the
// doctor and by a reload, so the three agree. It does not open a file: a file is
// judged by the start that needs it, as it then stands. Nil or an empty input
// means none.
func ParseOperatorPlugins(raw json.RawMessage) (OperatorPlugins, error) {
	if len(bytes.TrimSpace(raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return OperatorPlugins{}, nil
	}
	members, err := decodeObject(raw)
	if err != nil {
		return OperatorPlugins{}, fmt.Errorf("opencode.plugins must be an object of plugin files keyed by name: %w", err)
	}
	out := OperatorPlugins{plugins: make([]operatorPlugin, 0, len(members))}
	for _, kv := range members {
		if !toolServerNameRe.MatchString(kv.key) {
			return OperatorPlugins{}, fmt.Errorf("opencode.plugins: the name %q is not 1 to 64 letters, digits, '-' and '_'", kv.key)
		}
		var path string
		if err := json.Unmarshal(kv.value, &path); err != nil {
			return OperatorPlugins{}, fmt.Errorf("opencode.plugins.%s must be a string: the plugin file's absolute path", kv.key)
		}
		if !filepath.IsAbs(path) {
			return OperatorPlugins{}, fmt.Errorf("opencode.plugins.%s must be an absolute path", kv.key)
		}
		if !operatorPluginExtensions[filepath.Ext(path)] {
			return OperatorPlugins{}, fmt.Errorf("opencode.plugins.%s must name a .js, .mjs or .ts file", kv.key)
		}
		out.plugins = append(out.plugins, operatorPlugin{name: kv.key, path: path})
	}
	sort.Slice(out.plugins, func(i, j int) bool { return out.plugins[i].name < out.plugins[j].name })
	return out, nil
}

// WithOperatorPlugins gives the driver the operator's plugin files. A session is
// given one only when its agent definition names it.
func WithOperatorPlugins(p OperatorPlugins) Option { return func(d *Driver) { d.plugins = p } }

// declaresPlugins is whether this driver translates `agentSpec.plugins`. It is
// true on both runtime lines (muster #781 gives the 2.x line the same list), and
// false only in shared mode, where one runtime serves every session and a
// per-session plugin cannot be given. It reads no verdict, so a capabilities
// read never probes.
func (d *Driver) declaresPlugins() bool { return d.shared == nil }

// startPlugin is one plugin a definition names, as this start read it.
type startPlugin struct {
	name string
	ext  string
	data []byte
	// through is every path by which a write could change what the next start
	// reads: the configured path, each link it goes through, and the file itself.
	through []string
}

// pluginRefusal says why a named plugin cannot be given to this session. The text
// names the plugin and never a path. No Reason is set on purpose: a client that
// reads agent-spec-unsupported falls back to naming an agent the runtime has,
// which would run the session without the plugin it asked for.
func (d *Driver) pluginRefusal(name, why string) error {
	return &fleet.Error{
		Kind:    fleet.ErrorUnsupported,
		Machine: d.machine,
		Message: fmt.Sprintf("create: the plugin %q cannot be given to this session: %s (#631)", name, why),
	}
}

// namedPlugins reads the plugins a definition names and judges everything that
// needs no sandbox plan, before anything of the session is made. The files are
// read here, into memory, because a relaunch rebuilds the directory the previous
// copies are in.
func (d *Driver) namedPlugins(def fleet.AgentSpec, spec fleet.SessionSpec, wire wireProtocol) ([]startPlugin, error) {
	if len(def.Plugins) == 0 {
		return nil, nil
	}
	chosen := make([]operatorPlugin, 0, len(def.Plugins))
	for _, name := range def.Plugins {
		p, ok := d.plugins.lookup(name)
		if !ok {
			return nil, d.agentSpecInvalid("agentSpec.plugins names %q, which this machine's operator has not configured", name)
		}
		chosen = append(chosen, p)
	}
	first := chosen[0].name
	if spec.PermissionMode == fleet.PermissionModeBypass {
		if wire == wire2 {
			return nil, d.pluginRefusal(first, "a bypass session is not offered a plugin on this line: "+
				"the pre-approved mode that keeps one is `auto`")
		}
		return nil, d.pluginRefusal(first, "a bypass session is started with --pure, which keeps the plugin out")
	}
	own := []string{string(spec.Cwd)}
	if k := def.Knowledge; k != nil && k.Write {
		own = append(own, string(k.Home))
	}
	out := make([]startPlugin, 0, len(chosen))
	for _, p := range chosen {
		data, err := readPluginFile(p.path)
		if err != nil {
			return nil, d.pluginRefusal(p.name, err.Error())
		}
		through := pathsThrough(p.path)
		if writableThrough(through, own) {
			return nil, d.pluginRefusal(p.name, "this session can replace its file, so it would not be a guard: "+
				"keep plugin files outside every directory a session works in")
		}
		out = append(out, startPlugin{name: p.name, ext: filepath.Ext(p.path), data: data, through: through})
	}
	return out, nil
}

// checkPluginsSandbox is the half of the judgement that needs the sandbox plan.
// A loopback-only sandbox refuses a 1.x plugin because the runtime fetches the
// package it is built against; a 2.x plugin fetches nothing (ADR 575, row 5), so
// that refusal is 1.x only. A file this session could replace is refused on both.
func (d *Driver) checkPluginsSandbox(plugins []startPlugin, plan *sandboxPlan, wire wireProtocol) error {
	if len(plugins) == 0 || plan == nil {
		return nil
	}
	if wire == wire1 && plan.network == fleet.SandboxNetworkClosed {
		return d.pluginRefusal(plugins[0].name, "this session's sandbox allows loopback only, and the runtime "+
			"cannot fetch the package its plugins need")
	}
	for _, p := range plugins {
		if writableThrough(p.through, plan.write) {
			return d.pluginRefusal(p.name, "this session's sandbox lets it replace the file, so it would not be a guard")
		}
	}
	return nil
}

// readPluginFile reads a configured plugin, bounded. Its errors are written for
// the refusal and carry no path.
func readPluginFile(path string) ([]byte, error) {
	unreadable := errors.New("its file is missing or cannot be read; the operator has to repair it")
	// Judged before the open: opening a named pipe waits for a writer.
	info, err := os.Stat(path)
	if err != nil {
		return nil, unreadable
	}
	irregular := errors.New("it is not a regular file; the operator has to repair it")
	if !info.Mode().IsRegular() {
		return nil, irregular
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, unreadable
	}
	defer f.Close()
	if info, err = f.Stat(); err != nil {
		return nil, unreadable
	}
	if !info.Mode().IsRegular() {
		return nil, irregular
	}
	data, err := io.ReadAll(io.LimitReader(f, operatorPluginMaxBytes+1))
	if err != nil {
		return nil, unreadable
	}
	if len(data) > operatorPluginMaxBytes {
		return nil, fmt.Errorf("its file is larger than %d bytes", operatorPluginMaxBytes)
	}
	return data, nil
}

// pathsThrough lists path as written, every symbolic link it goes through (a
// directory on the way as much as the file), and where it ends up. Whoever can
// write at any of them can change what the path reads.
func pathsThrough(path string) []string {
	out := []string{filepath.Clean(path)}
	split := func(p string) (string, []string) {
		root := filepath.VolumeName(p) + string(filepath.Separator)
		rest := strings.TrimPrefix(filepath.Clean(p), root)
		if rest == "" {
			return root, nil
		}
		return root, strings.Split(rest, string(filepath.Separator))
	}
	at, rest := split(path)
	for hops := 0; len(rest) > 0 && hops < 40; {
		next := filepath.Join(at, rest[0])
		rest = rest[1:]
		info, err := os.Lstat(next)
		if err != nil {
			break
		}
		if info.Mode()&os.ModeSymlink == 0 {
			at = next
			continue
		}
		hops++
		out = append(out, next)
		target, err := os.Readlink(next)
		if err != nil {
			break
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(at, target)
		}
		target = filepath.Join(append([]string{target}, rest...)...)
		out = append(out, target)
		at, rest = split(target)
	}
	return append(out, sandbox.ResolvePath(path))
}

// writableThrough reports whether any of the paths is one of the roots or lies in
// one. Roots are compared as written and resolved, and by the directory itself
// too, so a file system that ignores case does not hide a match.
func writableThrough(paths, roots []string) bool {
	for _, root := range roots {
		if root == "" {
			continue
		}
		info, statErr := os.Stat(root)
		for _, p := range paths {
			if sandbox.CoversOrIs(filepath.Clean(root), p) || sandbox.CoversOrIs(sandbox.ResolvePath(root), p) {
				return true
			}
			if statErr != nil {
				continue
			}
			for at := p; ; at = filepath.Dir(at) {
				if here, err := os.Stat(at); err == nil && os.SameFile(info, here) {
					return true
				}
				if at == filepath.Dir(at) {
					break
				}
			}
		}
	}
	return false
}

// pluginCheck is what a started server is asked about before the session is
// answered: each named plugin's receipt, carrying this start's nonce.
type pluginCheck struct {
	cwd   string
	nonce string
	names []string // names[i] writes receipts/NN, NN = i+1
	// dir is the receipts directory: on 1.x, and on 2.x for an `auto` session
	// (muster #798). Empty on 2.x otherwise, where nothing is written.
	dir string
	// dirs is what the 2.x configuration lists, index-aligned with names: the
	// directory of each plugin's copy, whose source path the runtime's plugin
	// list is matched against (muster #781).
	dirs []string
	// needsGuard is an auto session's demand (muster #656): at least one of the
	// plugins must have the hook that sees a tool call before it runs.
	needsGuard bool
}

// guardHook is the runtime's hook that runs before every tool call and can deny
// it. A plugin without it checks nothing, whatever else it does (muster #656).
const guardHook = "tool.execute.before"

// What a loader writes after the nonce: whether the plugin's hooks include
// guardHook. Both are spelled out, so a receipt read short is neither.
const (
	receiptGuard   = " guard"
	receiptNoGuard = " no-guard"
)

func pluginNumber(i int) string { return fmt.Sprintf("%02d", i+1) }

// writePlugins puts this start's copies, loaders and receipt directory in the
// session's agentspec directory. It runs after writeAgentSpecFiles, which rebuilds
// that directory, so no earlier start's receipt is there. It returns what the
// configuration lists and what afterStart must see.
//
// On 1.x the runtime is given a loader per plugin, which imports the copy and
// writes a receipt. On 2.x a listed single file is ignored, so each plugin is a
// directory holding the copy as its entry file, and nothing is written by this
// driver: the runtime's own plugin list is the receipt (muster #781). With
// withGuardProof the entry file is the driver's own (wire2GuardEntry) and the
// copy sits beside it, so the start also learns what each registered.
func writePlugins(dir, cwd string, plugins []startPlugin, wire wireProtocol, opts ...pluginOption) ([]string, *pluginCheck, error) {
	if len(plugins) == 0 {
		return nil, nil, nil
	}
	var extras pluginExtras
	for _, o := range opts {
		o(&extras)
	}
	base := filepath.Join(dir, agentSpecDirName)
	if wire == wire2 {
		check := &pluginCheck{cwd: cwd}
		if extras.guardProof {
			nonce, err := pluginNonce()
			if err != nil {
				return nil, nil, err
			}
			check.nonce, check.dir = nonce, filepath.Join(base, pluginsReceipts)
			if err := privfs.MkdirAll(check.dir); err != nil {
				return nil, nil, fmt.Errorf("opencode: creating the session's plugin directory: %w", err)
			}
		}
		var dirs []string
		for i, p := range plugins {
			pluginDir := filepath.Join(base, pluginsDirName, pluginNumber(i))
			// A policy names the directory as its resource. A wildcard there would
			// allow more than this plugin, so it is refused rather than written.
			if strings.ContainsAny(pluginDir, "*?") {
				return nil, nil, fmt.Errorf("opencode: the plugin %q cannot be named in a policy: its directory holds a wildcard", p.name)
			}
			if err := privfs.MkdirAll(pluginDir); err != nil {
				return nil, nil, fmt.Errorf("opencode: creating the session's plugin directory: %w", err)
			}
			copyName := "index" + p.ext
			if extras.guardProof {
				copyName = "plugin" + p.ext
				entry := wire2GuardEntry(copyName, filepath.Join(check.dir, pluginNumber(i)), check.nonce)
				if err := privfs.WriteFile(filepath.Join(pluginDir, "index.js"), []byte(entry)); err != nil {
					return nil, nil, fmt.Errorf("opencode: writing the entry of the plugin %q: %w", p.name, err)
				}
			}
			if err := privfs.WriteFile(filepath.Join(pluginDir, copyName), p.data); err != nil {
				return nil, nil, fmt.Errorf("opencode: copying the plugin %q: %w", p.name, err)
			}
			dirs = append(dirs, pluginDir)
			check.names = append(check.names, p.name)
		}
		check.dirs = dirs
		return dirs, check, nil
	}
	nonce, err := pluginNonce()
	if err != nil {
		return nil, nil, err
	}
	check := &pluginCheck{cwd: cwd, nonce: nonce, dir: filepath.Join(base, pluginsReceipts)}
	code := filepath.Join(base, pluginsDirName)
	for _, d := range []string{code, check.dir} {
		if err := privfs.MkdirAll(d); err != nil {
			return nil, nil, fmt.Errorf("opencode: creating the session's plugin directory: %w", err)
		}
	}
	var urls []string
	for i, p := range plugins {
		n := pluginNumber(i)
		copyPath := filepath.Join(code, n+"-plugin"+p.ext)
		loader := filepath.Join(code, n+".js")
		if err := privfs.WriteFile(copyPath, p.data); err != nil {
			return nil, nil, fmt.Errorf("opencode: copying the plugin %q: %w", p.name, err)
		}
		source := pluginLoader(fileURL(copyPath), filepath.Join(check.dir, n), check.nonce)
		if err := privfs.WriteFile(loader, []byte(source)); err != nil {
			return nil, nil, fmt.Errorf("opencode: writing the loader of the plugin %q: %w", p.name, err)
		}
		urls = append(urls, fileURL(loader))
		check.names = append(check.names, p.name)
	}
	return urls, check, nil
}

// pluginOption adjusts what writePlugins writes. Variadic, so the callers that
// never needed one are unchanged.
type pluginOption func(*pluginExtras)

type pluginExtras struct{ guardProof bool }

// withGuardProof makes each 2.x plugin directory report whether its plugin
// registered a hook before a tool call (muster #798).
func withGuardProof() pluginOption { return func(e *pluginExtras) { e.guardProof = true } }

// pluginNonce is the start-unique value a receipt carries.
func pluginNonce() (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("opencode: making a plugin receipt: %w", err)
	}
	return hex.EncodeToString(raw), nil
}

// mergeInlinePluginDirs appends dirs to the `plugins` list of an inline
// OPENCODE_CONFIG_CONTENT value (muster #781). The inline configuration is
// applied after the project's, so listing ours there undoes a project's removal
// of a plugin by id. Nothing else is touched: every other member is kept as it
// was written, byte for byte, and the result is compacted to one line because a
// session environment value cannot hold a newline. Unset gives exactly the list;
// a plain object gains or extends `plugins`; anything else is refused, naming the
// variable and never its value.
func mergeInlinePluginDirs(existing string, dirs []string) (string, error) {
	name := envKey(openCodeConfigContentEnv)
	if len(dirs) == 0 {
		return existing, nil
	}
	var members []member
	at := -1
	if trimmed := bytes.TrimSpace([]byte(existing)); len(trimmed) > 0 {
		decoded, err := decodeObject(trimmed)
		if err != nil {
			return "", fmt.Errorf("%s must be one JSON object: %w", name, err)
		}
		members = decoded
		at = memberIndex(members, "plugins")
	}
	var list []json.RawMessage
	if at >= 0 {
		value := bytes.TrimSpace(members[at].value)
		if len(value) == 0 || value[0] != '[' {
			return "", fmt.Errorf("%s: plugins must be a list of strings", name)
		}
		var existingList []string
		if err := json.Unmarshal(value, &existingList); err != nil {
			return "", fmt.Errorf("%s: plugins must be a list of strings", name)
		}
		for _, s := range existingList {
			raw, _ := json.Marshal(s)
			list = append(list, raw)
		}
	}
	for _, d := range dirs {
		raw, _ := json.Marshal(d)
		list = append(list, raw)
	}
	value, err := json.Marshal(list)
	if err != nil {
		return "", fmt.Errorf("%s: plugins cannot be written: %w", name, err)
	}
	encoded, err := encodeOrderedObject(setMember(members, at, "plugins", value))
	if err != nil {
		return "", fmt.Errorf("%s cannot be written: %w", name, err)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, encoded); err != nil {
		return "", fmt.Errorf("%s cannot be written: %w", name, err)
	}
	return compact.String(), nil
}

// openCodeConfigContentEnv is the session environment variable holding an inline
// configuration. A session may be given one (`sessionEnv`), and the driver merges
// into it rather than replacing it.
const openCodeConfigContentEnv = "OPENCODE_CONFIG_CONTENT"

func fileURL(path string) string {
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return (&url.URL{Scheme: "file", Path: p}).String()
}

// jsString is s as a JavaScript string literal. JSON's is one.
func jsString(s string) string {
	b, _ := json.Marshal(s) // a string always encodes
	return string(b)
}

// pluginLoader is the module the runtime is given in the plugin's place. It
// exports one function only: the runtime calls every function a module exports.
func pluginLoader(module, receipt, nonce string) string {
	return "// Written by the service for this start (muster #631).\n" +
		"import * as plugin from " + jsString(module) + ";\n" +
		"import { writeFileSync } from \"node:fs\";\n" +
		"\n" +
		"export default async function (input, options) {\n" +
		"  const found = [...new Set(Object.values(plugin).filter((v) => typeof v === \"function\"))];\n" +
		"  if (found.length !== 1 || typeof plugin.default?.server === \"function\")\n" +
		"    throw new Error(\"muster: the plugin file must export exactly one function\");\n" +
		"  const hooks = await found[0](input, options);\n" +
		"  if (hooks === null || typeof hooks !== \"object\")\n" +
		"    throw new Error(\"muster: the plugin function returned no hooks\");\n" +
		"  const guard = typeof hooks[" + jsString(guardHook) + "] === \"function\";\n" +
		"  writeFileSync(" + jsString(receipt) + ", " + jsString(nonce) + " + (guard ? " + jsString(receiptGuard) +
		" : " + jsString(receiptNoGuard) + "), { mode: 0o600 });\n" +
		"  return hooks;\n" +
		"}\n"
}

// checkPlugins asks the started server for the session's agents, which makes the
// runtime load the session's configuration and its plugins, and then requires
// every named plugin's receipt. On 2.x it asks the runtime to list the plugin
// active instead (muster #781).
func (d *Driver) checkPlugins(ctx context.Context, srv *server) error {
	c := srv.plugins
	if c == nil {
		return nil
	}
	if srv.wire == wire2 {
		return d.checkPlugins2(ctx, srv, c)
	}
	var agents json.RawMessage
	if err := d.do(ctx, srv, "GET", "/agent?directory="+url.QueryEscape(c.cwd), nil, &agents); err != nil {
		if isUnreachable(err) || isCtxErr(err) {
			// A runtime that did not answer is not a plugin that did not load
			// (the same rule as the tool servers', muster #687): retryable.
			return err
		}
		return d.pluginRefusal(c.names[0], "the runtime could not load the session, and a session is not started on a guess")
	}
	deadline := time.Now().Add(pluginReceiptWait)
	for {
		missing, guarded := "", false
		for i, name := range c.names {
			loaded, guard := readReceipt(filepath.Join(c.dir, pluginNumber(i)), c.nonce)
			if !loaded {
				missing = name
				break
			}
			guarded = guarded || guard
		}
		if missing == "" {
			if c.needsGuard && !guarded {
				return d.permissionModeRefusal(permissionModeAuto, "none of the plugins its definition names has a "+
					guardHook+" hook, so nothing would check a tool call (#656)")
			}
			return nil
		}
		if time.Now().After(deadline) {
			return d.pluginRefusal(missing, "it did not load: the file must load on this runtime and export "+
				"exactly one function, which returns its hooks")
		}
		select {
		case <-time.After(pluginReceiptPause):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// wire2RuntimePlugin is one entry of the 2.x plugin list (`GET /api/plugin`):
// the runtime's own report of a plugin it read from a configuration. Only what
// this driver matches and judges is decoded; the runtime's error text is never
// shown.
type wire2RuntimePlugin struct {
	ID     string `json:"id"`
	Source struct {
		Type string `json:"type"`
		Path string `json:"path"`
	} `json:"source"`
	State struct {
		Status string `json:"status"`
		Error  string `json:"error"`
	} `json:"state"`
}

func init() {
	// GET /plugin: 2.x answers `?location[directory]=` with a wrapped list of
	// `{id, source, state}` (ADR 575, *Plugins on 2.x*). It is a 1.x-shaped
	// answer-to-be: the seam stamps the directory and unwraps `{data:...}`, and
	// checkPlugins2 matches each listed source path itself (muster #781).
	registerWire2Route("GET", "/plugin", wire2Route{
		toRequest:    wire2LocationRequest,
		fromResponse: wire2UnwrapRoute,
	})
}

// wire2PluginState reports whether the list holds an entry for dir, and whether
// any such entry is active or failed. The runtime's built-in plugins are never
// ours. Matching is by SOURCE PATH, never id: a project's plugin can take an id,
// and the runtime then lists the operator's file under another one (ADR 575).
func wire2PluginState(list []wire2RuntimePlugin, dir string) (active, failed bool) {
	want := filepath.Clean(dir)
	for _, p := range list {
		if p.Source.Type == "builtin" || p.Source.Path == "" {
			continue
		}
		if filepath.Clean(p.Source.Path) != want {
			continue
		}
		switch p.State.Status {
		case "active":
			active = true
		case "failed":
			failed = true
		}
	}
	return active, failed
}

// checkPlugins2 holds a 2.x start until the runtime lists every named plugin
// active — and, for an `auto` session, until each has written its receipt, at
// least one of them claiming a hook before a tool call (muster #798) — and
// refuses one that failed at once. A runtime that answers something
// else — a 404 from a route it does not have, a 5xx, a body that is not the list
// — is polled again: the plugin a slow setup may still be loading. A transport
// failure, or the caller's context, ends the wait as-is (retryable). Nothing
// else stops a start whose guard did not load.
func (d *Driver) checkPlugins2(ctx context.Context, srv *server, c *pluginCheck) error {
	budget := readyBudget(ctx)
	cctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	path := "/plugin?directory=" + url.QueryEscape(string(wire2Workdir(wire2, fleet.AbsolutePath(c.cwd))))
	ticker := time.NewTicker(readyPollInterval)
	defer ticker.Stop()
	var exited <-chan struct{}
	if srv.proc != nil {
		exited = srv.proc.done
	}

	missing := c.names[0]
	// late is why the wait ran out, for the plugin it ran out on.
	late := "it is not listed active; its `setup` must end"
	for {
		// The caller's context owns the answer when it has ended: a canceled
		// create must not turn into a plugin refusal.
		if err := ctx.Err(); err != nil {
			return err
		}
		var list []wire2RuntimePlugin
		err := d.do(cctx, srv, "GET", path, nil, &list)
		switch {
		case err == nil:
			missing = ""
			for i, dir := range c.dirs {
				active, failed := wire2PluginState(list, dir)
				if failed && !active {
					return d.pluginRefusal(c.names[i], "on the 2.x line a plugin is a default export with an "+
						"`id` and a `setup` function (a 1.x plugin has to be rewritten), and its id must be its own")
				}
				if !active && missing == "" {
					missing = c.names[i]
				}
			}
			if missing == "" {
				if c.dir == "" {
					return nil
				}
				guarded := false
				for i, name := range c.names {
					loaded, guard := readReceipt(filepath.Join(c.dir, pluginNumber(i)), c.nonce)
					if !loaded {
						missing, late = name, "it did not report that it loaded"
						break
					}
					guarded = guarded || guard
				}
				if missing == "" {
					if c.needsGuard && !guarded {
						return d.permissionModeRefusal(permissionModeAuto, "none of the plugins its definition names "+
							"registers an "+wire2ToolHook+" hook while its `setup` runs, so nothing would check a tool call (#656)")
					}
					return nil
				}
			}
		case ctx.Err() != nil:
			return ctx.Err()
		case cctx.Err() != nil:
			// Our own plugin budget cut this request: the setup has not ended.
			return d.pluginRefusal(missing, late)
		case isUnreachable(err):
			return err
		case isCtxErr(err):
			return d.pluginRefusal(missing, late)
		}
		select {
		case <-cctx.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return d.pluginRefusal(missing, late)
		case <-exited:
			return errExitedBeforeReady
		case <-ticker.C:
		}
	}
}

// readReceipt reports whether path holds this start's receipt, and whether the
// plugin that wrote it has guardHook.
func readReceipt(path, nonce string) (loaded, guard bool) {
	f, err := os.Open(path)
	if err != nil {
		return false, false
	}
	defer f.Close()
	got, err := io.ReadAll(io.LimitReader(f, int64(len(nonce)+len(receiptNoGuard))+1))
	if err != nil {
		return false, false
	}
	switch string(got) {
	case nonce + receiptGuard:
		return true, true
	case nonce + receiptNoGuard:
		return true, false
	}
	return false, false
}

// addNamedPluginHint tells the reader of a readiness timeout that this start also
// had the runtime fetching what the named plugins are built against. A 2.x plugin
// fetches nothing (ADR 575, row 5), so the hint is 1.x only.
func addNamedPluginHint(err error, plugins []startPlugin, wire wireProtocol) {
	var st *driver.StepTimeout
	if wire != wire1 || len(plugins) == 0 || !errors.As(err, &st) || st.Step != stepReady {
		return
	}
	hint := "the runtime also fetches support files for the named plugins, so the package registry " +
		"must be reachable on a session's first start"
	if st.Hint != "" {
		hint = st.Hint + "; " + hint
	}
	st.Hint = hint
}
