package opencode

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/futurelastic/muster/internal/driver"
)

// What a project asks the runtime to load before it answers (muster #722).
//
// An opencode session runs in the project the create names, and on the supported
// runtime a session loads the plugins that project's own configuration names
// (docs/install.md, "A session loads the plugins of the project it is started
// in"). Before it answers, the runtime resolves and installs the packages those
// plugins need; on the runtime measured (1.19.6, Linux) the install's npm AUDIT
// request never finished while the packages themselves did arrive, so a start in
// such a project spent longer than the driver's readiness budget and an ordinary
// session could end a create with the budget named (muster #722). The driver now
// sets `npm_config_audit=false` for a 1.x session (env.go), which cured it — 5 of
// 5 starts were ready in 5 to 9 s — so this file's hint is for the residue: a
// registry that is slow, or a runtime this setting does not cure, can still use up
// the budget. The message that names a budget should then name the project's
// plugins, because that is the one thing about the failure the caller can act on.
//
// This file is a best-effort READ of the project, not a promise about it: the
// plugin files are found the way the runtime finds them (a `plugin` or `plugins`
// directory under `.opencode`, a `.ts` or `.js` file) and the named ones from the
// project's own configuration, and what is found is only ever used to write a
// sentence. It reads the working directory alone and does not walk up to a parent
// project: naming a plugin the runtime would not load would send the operator
// after a plugin that was never the reason, which is worse than saying nothing.
// Anything unreadable or unparseable is skipped, and a project with nothing found
// yields no hint and today's message.

// ReadyTimeoutPluginEntry is the entry of `muster guide repair` that the hint
// names (muster #971): the guide is inside the binary, so it is on every machine
// that can print the hint. A test holds the guide to this name.
const ReadyTimeoutPluginEntry = "A create runs out of time in a project with plugins"

// readyTimeoutPluginHint is the sentence added to a readiness timeout when the
// session's project has plugins the runtime loads, naming them and pointing at
// the guide entry that says what to do. workdir is the project the session runs
// in.
func readyTimeoutPluginHint(workdir string) string {
	names := projectPluginNames(workdir)
	if len(names) == 0 {
		return ""
	}
	return "this session's project has plugins the runtime loads before it answers (" +
		pluginNamesPhrase(names) +
		"), and loading them can take longer than this budget to become ready; see `muster guide repair`, entry \"" +
		ReadyTimeoutPluginEntry + "\""
}

// projectPluginNames is the project's plugin names, as a person would look for
// them: the files under the project's own `.opencode/plugin` and
// `.opencode/plugins` directories (paths relative to the project), and the
// entries its own `opencode.json`/`opencode.jsonc` names under `plugin`. The
// order is files first (by name), then the configuration's entries in the order
// it lists them, deduplicated. A project with none yields nil.
func projectPluginNames(workdir string) []string {
	if workdir == "" {
		return nil
	}
	var names []string
	seen := map[string]bool{}
	add := func(name string) {
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		names = append(names, name)
	}
	// Files dropped in the project's own plugin directories.
	for _, dir := range []string{"plugin", "plugins"} {
		rel := filepath.Join(".opencode", dir)
		entries, err := os.ReadDir(filepath.Join(workdir, rel))
		if err != nil {
			continue
		}
		var found []string
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			switch strings.ToLower(filepath.Ext(e.Name())) {
			case ".js", ".ts":
				found = append(found, e.Name())
			}
		}
		sort.Strings(found)
		for _, name := range found {
			add(filepath.ToSlash(filepath.Join(rel, name)))
		}
	}
	// Entries in the project's own configuration files.
	for _, rel := range []string{
		"opencode.json", "opencode.jsonc",
		filepath.Join(".opencode", "opencode.json"),
		filepath.Join(".opencode", "opencode.jsonc"),
	} {
		for _, spec := range pluginSpecsIn(filepath.Join(workdir, rel)) {
			add(spec)
		}
	}
	return names
}

// pluginSpecsIn is the `plugin` entry of the configuration file at path, as a
// list of names. The entry may be a single string or a list; a list item may be a
// string or a `[name, options]` pair naming the plugin in its first element. A
// file that cannot be read or parsed, or that names no plugin, yields nil.
func pluginSpecsIn(path string) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var cfg struct {
		Plugin json.RawMessage `json:"plugin"`
	}
	if err := json.Unmarshal(stripJSONComments(data), &cfg); err != nil || len(cfg.Plugin) == 0 {
		return nil
	}
	// One name, not a list.
	var one string
	if err := json.Unmarshal(cfg.Plugin, &one); err == nil {
		if s := strings.TrimSpace(one); s != "" {
			return []string{s}
		}
		return nil
	}
	var list []json.RawMessage
	if err := json.Unmarshal(cfg.Plugin, &list); err != nil {
		return nil
	}
	var out []string
	for _, raw := range list {
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			if s = strings.TrimSpace(s); s != "" {
				out = append(out, s)
			}
			continue
		}
		// A `[name, options]` pair: the name is the first element.
		var pair []json.RawMessage
		if err := json.Unmarshal(raw, &pair); err == nil && len(pair) > 0 {
			if err := json.Unmarshal(pair[0], &s); err == nil {
				if s = strings.TrimSpace(s); s != "" {
					out = append(out, s)
				}
			}
		}
	}
	return out
}

// stripJSONComments removes `//` line comments and `/* */` block comments from
// JSONC so the configuration can be read with encoding/json, which has no
// reader for a commented file. It respects string literals, so a `//` inside a
// path or a URL is left alone. It does not attempt the other JSONC leniencies
// (a trailing comma stays an error), because a file it cannot parse is skipped
// and a plugin it cannot name costs only a sentence.
func stripJSONComments(data []byte) []byte {
	out := make([]byte, len(data))
	copy(out, data)
	for i := 0; i < len(out); i++ {
		switch out[i] {
		case '"':
			// Skip the string, honouring a backslash escape.
			for i++; i < len(out); i++ {
				if out[i] == '\\' {
					i++
					continue
				}
				if out[i] == '"' {
					break
				}
			}
		case '/':
			if i+1 >= len(out) {
				continue
			}
			switch out[i+1] {
			case '/':
				for i < len(out) && out[i] != '\n' {
					out[i] = ' '
					i++
				}
			case '*':
				out[i], out[i+1] = ' ', ' '
				i += 2
				for i < len(out) && !(out[i] == '*' && i+1 < len(out) && out[i+1] == '/') {
					if out[i] != '\n' {
						out[i] = ' '
					}
					i++
				}
				if i < len(out) {
					out[i] = ' '
					if i+1 < len(out) {
						out[i+1] = ' '
						i++
					}
				}
			}
		}
	}
	return out
}

// pluginNamesPhrase joins plugin names for a sentence, in backticks, keeping the
// list short: at most a handful are named and the rest counted. It never returns
// an empty string for a non-empty input.
func pluginNamesPhrase(names []string) string {
	const keep = 4
	shown, more := names, 0
	if len(shown) > keep {
		more = len(shown) - keep
		shown = shown[:keep]
	}
	quoted := make([]string, len(shown))
	for i, n := range shown {
		quoted[i] = "`" + n + "`"
	}
	phrase := strings.Join(quoted, ", ")
	if more > 0 {
		phrase += fmt.Sprintf(", and %d more", more)
	}
	return phrase
}

// addReadinessPluginHint adds the project's plugin hint to err, when err carries
// the readiness wait's own timeout and it has no hint yet. It is a no-op for any
// other error (a different step, a spawn failure, a refusal) and for a project
// with no plugins, so a start that failed for some other reason keeps its own
// answer.
func addReadinessPluginHint(err error, workdir string) {
	var st *driver.StepTimeout
	if !errors.As(err, &st) {
		return
	}
	if st.Step != stepReady || st.Hint != "" {
		return
	}
	st.Hint = readyTimeoutPluginHint(workdir)
}

// startLoadsProjectPlugins reports whether a start on this wire loads the
// project's own plugins, and so whether the hint applies. An ordinary session
// does, on either line. A pre-approved (bypass) session does on the 1.x line —
// `--pure` keeps the user's plugins out but not the project's own (muster #692)
// — and does not on the 2.x line, which starts it with the project's
// configuration disabled (`OPENCODE_DISABLE_PROJECT_CONFIG`, docs/adr/575).
// A 2.x session that names a plugin loads no other: its `plugin.use` policy
// denies every plugin then allows only the definition's directories (muster
// #781), so the project's plugins are kept out too.
func startLoadsProjectPlugins(preApproved bool, wire wireProtocol, named bool) bool {
	if wire == wire2 && named {
		return false
	}
	return !projectConfigDisabled(preApproved, wire)
}
