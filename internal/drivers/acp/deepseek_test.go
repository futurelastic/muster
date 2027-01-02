//go:build !windows

package acp

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
)

func TestDSHProjectKey(t *testing.T) {
	for name, c := range map[string]struct {
		cwd  string
		want string
	}{
		"a folder":              {"/srv/work/app", "--srv-work-app--"},
		"the root":              {"/", "--root--"},
		"leading separators":    {"///a", "--a--"},
		"one run of separators": {"/a//b/", "--a-b---"},
		"mixed separators":      {`C:\Users\a`, "--C-Users-a--"},
		"a space escaped":       {"/a b", "--a~0020b--"},
		"a dot stays":           {"./a", "--.-a--"},
		"a tilde escaped":       {"/a~b", "--a~007Eb--"},
		"an emoji escaped":      {"/a/\U0001F600", "--a-~D83D~DE00--"},
		"a long folder is cut":  {"/" + strings.Repeat("a", 300), "--" + strings.Repeat("a", 251) + "--"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := dshProjectKey(c.cwd)
			if err != nil || got != c.want {
				t.Errorf("%q: got %q (%v), want %q", c.cwd, got, err, c.want)
			}
		})
	}
	if _, err := dshProjectKey(""); err == nil {
		t.Error("an empty working folder was given a key")
	}
}

func TestDSHSegment(t *testing.T) {
	for name, c := range map[string]struct {
		raw  string
		want string
	}{
		"a session id": {"ses_abc-123", "ses_abc-123"},
		"a dot":        {".", "~002E"},
		"two dots":     {"..", "~002E~002E"},
		"a slash":      {"a/b", "a~002Fb"},
		"a space":      {"a b", "a~0020b"},
		"an emoji":     {"\U0001F600", "~D83D~DE00"},
		"a tilde":      {"~", "~007E"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := dshEncodeSegment(c.raw)
			if err != nil || got != c.want {
				t.Errorf("%q: got %q (%v), want %q", c.raw, got, err, c.want)
			}
		})
	}
	if _, err := dshEncodeSegment(""); err == nil {
		t.Error("an empty segment was encoded")
	}
}

func TestDSHGeneration(t *testing.T) {
	for name, c := range map[string]struct {
		name string
		v    int
		ok   bool
	}{
		"version zero":          {"session.jsonl", 0, true},
		"version four":          {"session.v4.jsonl", 4, true},
		"a big safe version":    {"session.v9007199254740991.jsonl", 9007199254740991, true},
		"zero with a v":         {"session.v0.jsonl", 0, false},
		"a leading zero":        {"session.v04.jsonl", 0, false},
		"another file":          {"session.v4.jsonl.tmp", 0, false},
		"no number":             {"session.v.jsonl", 0, false},
		"a negative number":     {"session.v-1.jsonl", 0, false},
		"too large a number":    {"session.v9007199254740992.jsonl", 0, false},
		"another kind of file":  {"other.jsonl", 0, false},
		"a compressed sibling":  {"session.v4.jsonl.gz", 0, false},
		"a name with a suffix":  {"x-session.v4.jsonl", 0, false},
		"a generation as prose": {"session.vfour.jsonl", 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			v, ok := dshGeneration(c.name)
			if ok != c.ok || (ok && v != c.v) {
				t.Errorf("%q: got %d, %v; want %d, %v", c.name, v, ok, c.v, c.ok)
			}
		})
	}
}

func TestDSHGuardInject(t *testing.T) {
	patch := dshPatchText(false, "/r/receipt", "abc", "musterGuard", "muster-guard")
	if !guardInjectOK(patch, "musterGuard") {
		t.Error("the written patch does not require the guard's service")
	}
	for name, c := range map[string]struct {
		patch   string
		service string
		want    bool
	}{
		"another service":      {string(patch), "other", false},
		"no service named":     {string(patch), "", false},
		"the row is absent":    {"- id: acp\n  config: {}\n", "musterGuard", false},
		"the list is a scalar": {"- id: acp\n  inject: musterGuard\n", "musterGuard", false},
		"quoted item":          {"- id: acp\n  inject: [acpAppStartup, 'musterGuard']\n", "musterGuard", true},
		"double quoted item":   {"- id: acp\n  inject: [\"acpAppStartup\", \"musterGuard\"]\n", "musterGuard", true},
		"only the first row":   {"- id: acp\n  inject: [acpAppStartup]\n- id: guard\n  inject: [musterGuard]\n", "musterGuard", false},
		"no inject key":        {"- id: acp\n  config: {}\n", "musterGuard", false},
		"among others":         {"- id: acp\n  inject: [acpAppStartup, other, musterGuard]\n", "musterGuard", true},
		"a prefix of another":  {"- id: acp\n  inject: [musterGuard2]\n", "musterGuard", false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := guardInjectOK([]byte(c.patch), c.service); got != c.want {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestDSHPatch(t *testing.T) {
	for _, preApproved := range []bool{false, true} {
		wantMode, wantPolicy := "workspace-write", "ask"
		if preApproved {
			wantMode, wantPolicy = "danger-full-access", "never"
		}
		if mode, policy := dshLaunchSettings(preApproved); mode != wantMode || policy != wantPolicy {
			t.Errorf("preApproved=%v: launch settings %q/%q, want %q/%q", preApproved, mode, policy, wantMode, wantPolicy)
		}
		patch := string(dshPatchText(preApproved, "/r/receipt", "abc", "musterGuard", "muster-guard"))
		for _, id := range []string{"session-log-deepseek", "plugin-package-inventory-deepseek", "tool-workflow", "permission"} {
			if !dshRowDisabled(patch, id) {
				t.Errorf("preApproved=%v: the %s row is not disabled in:\n%s", preApproved, id, patch)
			}
		}
		if got := dshField(patch, "sandbox-policy", "mode"); got != wantMode {
			t.Errorf("preApproved=%v: sandbox-policy mode %q, want %q", preApproved, got, wantMode)
		}
		if got := dshField(patch, "approval", "policy"); got != wantPolicy {
			t.Errorf("preApproved=%v: approval policy %q, want %q", preApproved, got, wantPolicy)
		}
		if !strings.Contains(patch, "root: !!js dshHomePath('sessions')") || !strings.Contains(patch, "compression: none") {
			t.Errorf("preApproved=%v: the session log is not kept uncompressed under $DSH_HOME:\n%s", preApproved, patch)
		}
		at := dshGuardRow.FindStringSubmatch(patch)
		if at == nil || at[1] != "muster-guard" || at[2] != "/r/receipt" || at[3] != "abc" || at[4] != "musterGuard" {
			t.Errorf("preApproved=%v: the guard row is %q", preApproved, at)
		}
		if !guardInjectOK([]byte(patch), "musterGuard") {
			t.Errorf("preApproved=%v: the acp row does not require the guard's service:\n%s", preApproved, patch)
		}
	}
	// A quote in the package name or service cannot break out of the YAML scalar.
	patched := string(dshPatchText(false, "/r/r'x", "a'b", "musterGuard", "muster-guard"))
	if !strings.Contains(patched, "receipt: '/r/r''x'") || !strings.Contains(patched, "nonce: 'a''b'") {
		t.Errorf("a quote was not doubled:\n%s", patched)
	}
}

func TestDSHManifest(t *testing.T) {
	var got struct {
		Dependencies map[string]string `json:"dependencies"`
		DSH          struct {
			Profile struct {
				Bundles []string `json:"bundles"`
			} `json:"profile"`
		} `json:"dsh"`
	}
	if err := json.Unmarshal(dshManifestText("muster-guard"), &got); err != nil {
		t.Fatal(err)
	}
	for _, dep := range []string{"@deepseek-ai/dsh-base", "@deepseek-ai/dsh-acp-app"} {
		if got.Dependencies[dep] != "0.3.0-rc.5" {
			t.Errorf("%s is %q, want the pinned 0.3.0-rc.5", dep, got.Dependencies[dep])
		}
	}
	if got.Dependencies["muster-guard"] != "*" {
		t.Errorf("the guard dependency is %q", got.Dependencies["muster-guard"])
	}
	if len(got.DSH.Profile.Bundles) != 2 || got.DSH.Profile.Bundles[0] != "@deepseek-ai/dsh-base" ||
		got.DSH.Profile.Bundles[1] != "@deepseek-ai/dsh-acp-app" {
		t.Errorf("the bundles are %v", got.DSH.Profile.Bundles)
	}
}

func TestDSHGuardPackage(t *testing.T) {
	dir := t.TempDir()
	if _, err := guardPackage(dir); err == nil || !strings.Contains(err.Error(), "no package.json") {
		t.Errorf("without package.json: %v", err)
	}
	for name, c := range map[string]struct {
		raw  string
		want string
	}{
		"a plain name":   {`{"name":"muster-guard"}`, "muster-guard"},
		"a scoped name":  {`{"name":"@muster/guard"}`, "@muster/guard"},
		"no name":        {`{"type":"module"}`, "names no package"},
		"not JSON":       {`{`, "names no package"},
		"a path":         {`{"name":"muster/guard"}`, "not a plain package name"},
		"an empty scope": {`{"name":"@/guard"}`, "not a plain package name"},
		"whitespace":     {`{"name":"muster guard"}`, "not a plain package name"},
	} {
		t.Run(name, func(t *testing.T) {
			must(t, os.WriteFile(filepath.Join(dir, "package.json"), []byte(c.raw), 0o600))
			got, err := guardPackage(dir)
			if c.want == "muster-guard" || c.want == "@muster/guard" {
				if err != nil || got != c.want {
					t.Errorf("got %q (%v), want %q", got, err, c.want)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("got %q (%v), want an error saying %q", got, err, c.want)
			}
		})
	}
}

func TestValidGuardService(t *testing.T) {
	for name, c := range map[string]struct {
		service string
		ok      bool
	}{
		"a plain name":       {"musterGuard", true},
		"a dotted name":      {"muster.guard", true},
		"a dashed name":      {"muster-guard_1", true},
		"empty":              {"", false},
		"a leading digit":    {"1guard", false},
		"a space":            {"muster guard", false},
		"a colon":            {"a:b", false},
		"a quote":            {"a'b", false},
		"a slash":            {"a/b", false},
		"a long one over 64": {"a" + strings.Repeat("b", 64), false},
		"exactly 64":         {"a" + strings.Repeat("b", 63), true},
	} {
		t.Run(name, func(t *testing.T) {
			if got := ValidGuardService(c.service); got != c.ok {
				t.Errorf("%q: got %v, want %v", c.service, got, c.ok)
			}
		})
	}
}

func TestDSHInteger(t *testing.T) {
	for raw, want := range map[string]bool{
		"0": true, "1": true, "9007199254740991": true,
		"-1": false, "-0": false, "1.5": false, "1e3": true,
		`"1"`: false, "true": false, "9007199254740992": false, "": false,
	} {
		if _, ok := dshInteger(json.RawMessage(raw)); ok != want {
			t.Errorf("%s: accepted %v, want %v", raw, ok, want)
		}
	}
}

func dshLogBytes(t *testing.T, lines ...any) []byte {
	t.Helper()
	var b strings.Builder
	for _, l := range lines {
		raw, err := json.Marshal(l)
		must(t, err)
		b.Write(raw)
		b.WriteByte('\n')
	}
	return []byte(b.String())
}

func dshTestHeader(id string, version int) map[string]any {
	return map[string]any{"type": "session", "version": version, "id": id, "createdAt": int64(1700000000000),
		"isSeeded": false, "delegationDepth": 0, "cwd": "/work"}
}

func dshTestEvent(seq int, typ string, data map[string]any) map[string]any {
	return map[string]any{"type": typ, "seq": seq, "time": int64(1700000000000), "data": data}
}

func dshWriteLogFile(t *testing.T, path string, raw []byte) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(path), 0o700))
	must(t, os.WriteFile(path, raw, 0o600))
}

func TestDSHReadLog(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, lines ...any) string {
		p := filepath.Join(dir, name)
		dshWriteLogFile(t, p, dshLogBytes(t, lines...))
		return p
	}
	// The last recorded event of each kind wins; other events are ignored.
	p := write("good.jsonl", dshTestHeader("ses_1", 4),
		dshTestEvent(1, "sandbox/mode", map[string]any{"mode": "read-only"}),
		dshTestEvent(2, "approval/policy", map[string]any{"policy": "never"}),
		dshTestEvent(3, "message", map[string]any{"text": "hi"}),
		dshTestEvent(4, "sandbox/mode", map[string]any{"mode": "workspace-write"}),
		dshTestEvent(5, "approval/policy", map[string]any{"policy": "ask"}),
	)
	got, err := dshReadLog(p, 4, "ses_1")
	if err != nil || got.sandbox != "workspace-write" || got.approval != "ask" {
		t.Errorf("read %+v (%v), want workspace-write/ask", got, err)
	}

	// A final line without a newline is a torn write, as the agent's own reader
	// treats it.
	raw := dshLogBytes(t, dshTestHeader("ses_1", 4), dshTestEvent(1, "sandbox/mode", map[string]any{"mode": "read-only"}))
	raw = append(raw, []byte(`{"type":"sandbox/mode","data":{"mode":"danger-full-access"`)...)
	p = filepath.Join(dir, "torn.jsonl")
	dshWriteLogFile(t, p, raw)
	got, err = dshReadLog(p, 4, "ses_1")
	if err != nil || got.sandbox != "read-only" {
		t.Errorf("a torn final line changed the read: %+v (%v)", got, err)
	}

	for name, c := range map[string]struct {
		raw  []byte
		v    int
		id   string
		says string
	}{
		"no file":                      {nil, 4, "ses_1", "cannot be read"},
		"an empty file":                {[]byte{}, 4, "ses_1", "no complete header"},
		"not an object":                {[]byte("[1]\n"), 4, "ses_1", "corrupt header"},
		"no newline":                   {[]byte(`{"type":"session"}`), 4, "ses_1", "no complete header"},
		"wrong type":                   {dshLogBytes(t, map[string]any{"type": "other", "version": 4, "id": "ses_1", "createdAt": 1, "isSeeded": false, "delegationDepth": 0}), 4, "ses_1", "corrupt header"},
		"wrong version":                {dshLogBytes(t, dshTestHeader("ses_1", 3)), 4, "ses_1", "corrupt header"},
		"wrong id":                     {dshLogBytes(t, dshTestHeader("ses_2", 4)), 4, "ses_1", "corrupt header"},
		"missing field":                {dshLogBytes(t, map[string]any{"type": "session", "version": 4, "id": "ses_1", "createdAt": 1, "isSeeded": false}), 4, "ses_1", "corrupt header"},
		"unknown field":                {dshLogBytes(t, map[string]any{"type": "session", "version": 4, "id": "ses_1", "createdAt": 1, "isSeeded": false, "delegationDepth": 0, "extra": 1}), 4, "ses_1", "corrupt header"},
		"negative depth":               {dshLogBytes(t, map[string]any{"type": "session", "version": 4, "id": "ses_1", "createdAt": 1, "isSeeded": false, "delegationDepth": -1}), 4, "ses_1", "corrupt header"},
		"string createdAt":             {dshLogBytes(t, map[string]any{"type": "session", "version": 4, "id": "ses_1", "createdAt": "1", "isSeeded": false, "delegationDepth": 0}), 4, "ses_1", "corrupt header"},
		"relative cwd":                 {dshLogBytes(t, map[string]any{"type": "session", "version": 4, "id": "ses_1", "createdAt": 1, "isSeeded": false, "delegationDepth": 0, "cwd": "work"}), 4, "ses_1", "corrupt header"},
		"bad origin":                   {dshLogBytes(t, map[string]any{"type": "session", "version": 4, "id": "ses_1", "createdAt": 1, "isSeeded": false, "delegationDepth": 0, "origin": "other"}), 4, "ses_1", "corrupt header"},
		"good origin":                  {dshLogBytes(t, map[string]any{"type": "session", "version": 4, "id": "ses_1", "createdAt": 1, "isSeeded": false, "delegationDepth": 0, "origin": "subagent", "parentSession": "ses_0", "agentPreset": "a"}), 4, "ses_1", ""},
		"an event not an object":       {append(dshLogBytes(t, dshTestHeader("ses_1", 4)), []byte("[]\n")...), 4, "ses_1", "corrupt event"},
		"an event without a type":      {append(dshLogBytes(t, dshTestHeader("ses_1", 4)), []byte("{}\n")...), 4, "ses_1", "without a type"},
		"a bad sandbox mode":           {dshLogBytes(t, dshTestHeader("ses_1", 4), dshTestEvent(1, "sandbox/mode", map[string]any{"mode": "root"})), 4, "ses_1", "corrupt permission event"},
		"a sandbox mode not text":      {dshLogBytes(t, dshTestHeader("ses_1", 4), dshTestEvent(1, "sandbox/mode", map[string]any{"mode": 1})), 4, "ses_1", "corrupt permission event"},
		"a sandbox event with no data": {dshLogBytes(t, dshTestHeader("ses_1", 4), map[string]any{"type": "sandbox/mode", "seq": 1}), 4, "ses_1", "corrupt permission event"},
		"a bad approval policy":        {dshLogBytes(t, dshTestHeader("ses_1", 4), dshTestEvent(1, "approval/policy", map[string]any{"policy": "auto"})), 4, "ses_1", "corrupt permission event"},
	} {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "session.v4.jsonl")
			if c.raw != nil {
				dshWriteLogFile(t, p, c.raw)
			}
			_, err := dshReadLog(p, c.v, c.id)
			if c.says == "" {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.says) {
				t.Errorf("got %v, want an error saying %q", err, c.says)
			}
		})
	}
	if _, err := dshReadLog(filepath.Join(dir, "gone.jsonl"), 4, "ses_1"); err == nil || !strings.Contains(err.Error(), "cannot be read") {
		t.Errorf("without the file: %v", err)
	}
}

func TestDSHLatestLog(t *testing.T) {
	root := t.TempDir()
	cwd, id := "/work/dir", "ses_1"
	key, err := dshProjectKey(cwd)
	must(t, err)
	seg, err := dshEncodeSegment(id)
	must(t, err)
	dir := filepath.Join(root, key, seg)
	dshWriteLogFile(t, filepath.Join(dir, "session.jsonl"), dshLogBytes(t, dshTestHeader(id, 0)))
	dshWriteLogFile(t, filepath.Join(dir, "session.v3.jsonl"), dshLogBytes(t, dshTestHeader(id, 3)))
	want4 := filepath.Join(dir, "session.v4.jsonl")
	dshWriteLogFile(t, want4, dshLogBytes(t, dshTestHeader(id, 4)))
	dshWriteLogFile(t, filepath.Join(dir, "session.v9.jsonl.bak"), []byte("x"))
	// A folder named like a generation is not one.
	must(t, os.MkdirAll(filepath.Join(dir, "session.v99.jsonl"), 0o700))

	path, version, found, err := dshLatestLog(root, cwd, id)
	if err != nil || !found || version != 4 || path != want4 {
		t.Errorf("latest log %q v%d found=%v (%v), want %q v4", path, version, found, err, want4)
	}
	// Only an older generation: it is the one read.
	path, version, found, err = dshLatestLog(root, "/work/other", id)
	if err != nil || found || path != "" {
		t.Errorf("without a log: %q v%d found=%v (%v)", path, version, found, err)
	}
	onlyOld := filepath.Join(root, key, "ses_2")
	dshWriteLogFile(t, filepath.Join(onlyOld, "session.v2.jsonl"), dshLogBytes(t, dshTestHeader("ses_2", 2)))
	path, version, found, err = dshLatestLog(root, cwd, "ses_2")
	if err != nil || !found || version != 2 || path != filepath.Join(onlyOld, "session.v2.jsonl") {
		t.Errorf("the older generation is %q v%d found=%v (%v)", path, version, found, err)
	}
	// A folder with no generation in it is no log.
	must(t, os.MkdirAll(filepath.Join(root, key, "ses_3"), 0o700))
	if _, _, found, err := dshLatestLog(root, cwd, "ses_3"); err != nil || found {
		t.Errorf("an empty session folder says found=%v (%v)", found, err)
	}
	if _, _, _, err := dshLatestLog(root, cwd, ""); err == nil {
		t.Error("an empty id was looked up")
	}
	if _, _, _, err := dshLatestLog(root, "", id); err == nil {
		t.Error("an empty cwd was looked up")
	}
}

func TestDSHRecordedPermissions(t *testing.T) {
	writeLog := func(t *testing.T, sessionDir, cwd, id string, version int, raw []byte) {
		t.Helper()
		key, err := dshProjectKey(cwd)
		must(t, err)
		seg, err := dshEncodeSegment(id)
		must(t, err)
		dshWriteLogFile(t, filepath.Join(dshHome(filepath.Join(sessionDir, homeName)), "sessions", key, seg,
			"session.v"+map[int]string{4: "4", 3: "3"}[version]+".jsonl"), raw)
	}
	cwd, id := "/work/app", "ses_1"
	for name, c := range map[string]struct {
		raw     []byte
		pre     bool
		says    string
		noWrite bool
	}{
		"no log": {noWrite: true},
		"matching": {raw: dshLogBytes(t, dshTestHeader(id, 4), dshTestEvent(1, "sandbox/mode", map[string]any{"mode": "workspace-write"}),
			dshTestEvent(2, "approval/policy", map[string]any{"policy": "ask"}))},
		"matching pre-approved": {pre: true, raw: dshLogBytes(t, dshTestHeader(id, 4),
			dshTestEvent(1, "sandbox/mode", map[string]any{"mode": "danger-full-access"}),
			dshTestEvent(2, "approval/policy", map[string]any{"policy": "never"}))},
		"a looser sandbox recorded": {raw: dshLogBytes(t, dshTestHeader(id, 4),
			dshTestEvent(1, "sandbox/mode", map[string]any{"mode": "danger-full-access"})),
			says: `sandbox/mode "danger-full-access", which outranks the launch setting "workspace-write"`},
		"a stricter sandbox recorded": {raw: dshLogBytes(t, dshTestHeader(id, 4),
			dshTestEvent(1, "sandbox/mode", map[string]any{"mode": "read-only"})),
			says: `sandbox/mode "read-only", which outranks the launch setting "workspace-write"`},
		"a looser approval recorded": {raw: dshLogBytes(t, dshTestHeader(id, 4),
			dshTestEvent(1, "approval/policy", map[string]any{"policy": "never"})),
			says: `approval/policy "never", which outranks the launch setting "ask"`},
		"the pre-approved launch against a recorded narrower mode": {pre: true, raw: dshLogBytes(t, dshTestHeader(id, 4),
			dshTestEvent(1, "sandbox/mode", map[string]any{"mode": "workspace-write"})),
			says: `sandbox/mode "workspace-write", which outranks the launch setting "danger-full-access"`},
		"the newest mode wins": {raw: dshLogBytes(t, dshTestHeader(id, 4),
			dshTestEvent(1, "sandbox/mode", map[string]any{"mode": "read-only"}),
			dshTestEvent(2, "sandbox/mode", map[string]any{"mode": "workspace-write"}))},
		"the newest approval is behind the first": {raw: dshLogBytes(t, dshTestHeader(id, 4),
			dshTestEvent(1, "approval/policy", map[string]any{"policy": "never"}),
			dshTestEvent(2, "approval/policy", map[string]any{"policy": "ask"}))},
		"a corrupt log": {raw: []byte("not json\n"), says: "the session's log cannot be checked before it is started again"},
		"a corrupt recorded event": {raw: dshLogBytes(t, dshTestHeader(id, 4),
			dshTestEvent(1, "sandbox/mode", map[string]any{"mode": "root"})),
			says: "the session's log cannot be checked before it is started again"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if !c.noWrite {
				writeLog(t, dir, cwd, id, 4, c.raw)
			}
			err := dshRecordedPermissions(dir, cwd, id, c.pre)
			if c.says == "" {
				if err != nil {
					t.Errorf("unexpected refusal: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.says) {
				t.Errorf("got %v, want an error saying %q", err, c.says)
			}
			var refused *startError
			if err != nil && (!errors.As(err, &refused) || refused.kind != fleet.ErrorUnsupported) {
				t.Errorf("the refusal is %T, want an unsupported start refusal", err)
			}
		})
	}
	// The newest generation decides over an older one that recorded another mode.
	dir := t.TempDir()
	writeLog(t, dir, cwd, id, 3, dshLogBytes(t, dshTestHeader(id, 3),
		dshTestEvent(1, "sandbox/mode", map[string]any{"mode": "danger-full-access"})))
	writeLog(t, dir, cwd, id, 4, dshLogBytes(t, dshTestHeader(id, 4),
		dshTestEvent(1, "sandbox/mode", map[string]any{"mode": "workspace-write"})))
	if err := dshRecordedPermissions(dir, cwd, id, false); err != nil {
		t.Errorf("the older generation decided: %v", err)
	}
}
