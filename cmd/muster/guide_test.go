package main

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/futurelastic/muster/internal/drivers/opencode"
	"github.com/futurelastic/muster/internal/service"
)

// muster #745: the guide is prose inside the binary, so nothing but these tests
// stops it naming a command, a flag, a route or a doctor row that is not there.

var (
	codeSpan   = regexp.MustCompile("`([^`]+)`")
	spanFlag   = regexp.MustCompile(`--[a-z][a-z-]*`)
	guideRoute = regexp.MustCompile(`(?:(GET|POST|PUT|PATCH|DELETE) )?(/v1/[A-Za-z0-9_./{}-]*)`)
)

// codeIn is every piece of text a reader would copy: each line of a fenced block,
// and each inline code span.
func codeIn(md string) []string {
	var out, prose []string
	fenced := false
	for _, line := range strings.Split(md, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			fenced = !fenced
			continue
		}
		if fenced {
			out = append(out, strings.TrimSpace(line))
		} else {
			prose = append(prose, line)
		}
	}
	// A span may wrap onto the next line.
	for _, m := range codeSpan.FindAllStringSubmatch(strings.Join(prose, "\n"), -1) {
		out = append(out, strings.Join(strings.Fields(m[1]), " "))
	}
	return out
}

// commandProblem says why a piece of code text names something the binary does
// not have, or "" when it is fine or is not about muster.
func commandProblem(code string) string {
	code, _, _ = strings.Cut(code, " #")
	words := strings.Fields(code)
	if len(words) == 0 {
		return ""
	}
	everyFlag := []string{"--help", "--version"}
	for _, v := range cliVerbs {
		everyFlag = append(everyFlag, flagNames(verbFlagSet(v, &cliFlags{}))...)
	}
	if strings.HasPrefix(words[0], "--") { // a flag named on its own
		for _, f := range spanFlag.FindAllString(code, -1) {
			if !slices.Contains(everyFlag, f) {
				return "no command has the flag " + f
			}
		}
		return ""
	}
	if words[0] != "muster" || len(words) == 1 {
		return ""
	}
	words = words[1:]
	if strings.HasPrefix(words[0], "<") { // `muster <command> --help`
		return ""
	}
	if words[0] == "-h" || words[0] == "--help" || words[0] == "--version" {
		return ""
	}
	path, rest := words[0], words[1:]
	if _, ok := findGroup(path); ok {
		if len(rest) == 0 || rest[0] == "--help" {
			return ""
		}
		path, rest = path+" "+rest[0], rest[1:]
	}
	v, ok := findVerb(path)
	if !ok {
		return "there is no command muster " + path
	}
	have := append(flagNames(verbFlagSet(v, &cliFlags{})), "--help")
	for _, w := range rest {
		// What follows `--` belongs to another program.
		if w == "--" {
			break
		}
		if strings.HasPrefix(w, "--") {
			name, _, _ := strings.Cut(w, "=")
			if !slices.Contains(have, name) {
				return "muster " + path + " has no flag " + name
			}
		}
	}
	return ""
}

func TestGuideCommandCheckerCatchesWhatTheAppDoesNotHave(t *testing.T) {
	for code, bad := range map[string]bool{
		"muster docter":                 true,
		"muster doctor --ofline":        true,
		"muster service remove":         true,
		"muster key show --config=x":    true,
		"--no-such-flag":                true,
		"muster doctor --offline":       false,
		"muster doctor --skip=runtime":  false,
		"muster machine-list --help":    false,
		"muster <command> --help":       false,
		"muster --version  # the build": false,
		"muster run-default -- x --y":   false,
		"muster run-default --y -- x":   true,
		"journalctl --user -u muster":   false,
		"--adopt <unit>":                false,
	} {
		if got := commandProblem(code); (got != "") != bad {
			t.Errorf("commandProblem(%q) = %q, want a problem: %v", code, got, bad)
		}
	}
}

// Every command and flag the guide, a help text or a doctor message names is one
// this build has.
func TestGuideAndHelpNameOnlyRealCommandsAndFlags(t *testing.T) {
	texts := map[string]string{"usageTop": usageTop()}
	for _, topic := range guideTopics {
		md, ok := guideText(topic.name)
		if !ok || !strings.HasPrefix(md, "# ") {
			t.Fatalf("topic %q has no Markdown", topic.name)
		}
		texts["guide "+topic.name] = md
	}
	for _, v := range cliVerbs {
		texts["help "+v.path] = verbHelp(v)
		if problem := commandProblem(v.example); problem != "" || !strings.HasPrefix(v.example, "muster "+v.path) {
			t.Errorf("%s: example %q: %s", v.path, v.example, problem)
		}
	}
	for _, g := range cliGroups {
		texts["help "+g.name] = groupHelp(g)
		if problem := commandProblem(g.example); problem != "" || !strings.HasPrefix(g.example, "muster "+g.name+" ") {
			t.Errorf("%s: example %q: %s", g.name, g.example, problem)
		}
	}
	for name, text := range texts {
		for _, code := range codeIn(text) {
			if problem := commandProblem(code); problem != "" {
				t.Errorf("%s names `%s`: %s", name, code, problem)
			}
		}
	}
}

// Help and guide reach a computer that has only the release: they name no file of
// the source repository, and hold no secret, address or person.
func TestGuideAndHelpHoldNoRepositoryFileOrAddress(t *testing.T) {
	banned := map[string]*regexp.Regexp{
		"a docs/ or scripts/ path": regexp.MustCompile(`(^|[^/\w.-])(docs|scripts|internal|cmd)/|\.githooks`),
		"a repository document":    regexp.MustCompile(`\.md\b|\bADR\b|§|README`),
		"an e-mail address":        regexp.MustCompile(`[A-Za-z0-9._-]+@[A-Za-z0-9-]+\.[a-z]{2,}`),
		"a token or key":           regexp.MustCompile(`[A-Za-z0-9_-]{32,}|ed25519:[A-Za-z0-9+/]{20,}`),
		// The guide is read in a terminal as often as rendered.
		"an HTML entity": regexp.MustCompile(`&[a-z]+;|&#\d+;`),
	}
	ip := regexp.MustCompile(`\b\d{1,3}(\.\d{1,3}){3}\b`)
	texts := []string{usageTop()}
	for _, topic := range guideTopics {
		md, _ := guideText(topic.name)
		texts = append(texts, md)
	}
	for _, v := range cliVerbs {
		texts = append(texts, verbHelp(v))
	}
	for _, g := range cliGroups {
		texts = append(texts, groupHelp(g))
	}
	for _, text := range texts {
		first, _, _ := strings.Cut(text, "\n")
		for what, re := range banned {
			if m := re.FindString(text); m != "" {
				t.Errorf("%q holds %s: %q", first, what, m)
			}
		}
		for _, m := range ip.FindAllString(text, -1) {
			if m != "127.0.0.1" && m != "0.0.0.0" {
				t.Errorf("%q holds an address: %s", first, m)
			}
		}
	}
}

// routeExists matches a path written in the guide against the routes of this
// build, where a {name} segment stands for anything.
func routeExists(paths map[string]map[string]any, method, path string) bool {
	want := strings.Split(strings.TrimRight(path, "./"), "/")
	for route, methods := range paths {
		have := strings.Split(route, "/")
		if len(have) != len(want) {
			continue
		}
		match := true
		for i := range have {
			if have[i] != want[i] && !strings.HasPrefix(have[i], "{") {
				match = false
				break
			}
		}
		if _, ok := methods[strings.ToLower(method)]; match && (ok || method == "") {
			return true
		}
	}
	return false
}

func TestGuideNamesOnlyRoutesThisBuildServes(t *testing.T) {
	srv := httptest.NewServer(service.NewMux(service.New("test-machine"), service.Config{
		Principals: []service.Principal{{Name: "reader", Token: "t-reader", Grants: []service.Grant{service.GrantRead}}},
	}))
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/openapi.json", nil)
	req.Header.Set("Authorization", "Bearer t-reader")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var doc struct {
		Paths map[string]map[string]any `json:"paths"`
	}
	raw, _ := io.ReadAll(resp.Body)
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc.Paths) == 0 {
		t.Fatalf("no route list (status %d): %v", resp.StatusCode, err)
	}
	if routeExists(doc.Paths, "", "/v1/no-such-route") {
		t.Fatal("the matcher accepts a route that is not there")
	}
	seen := 0
	for _, topic := range guideTopics {
		md, _ := guideText(topic.name)
		for _, m := range guideRoute.FindAllStringSubmatch(md, -1) {
			seen++
			if !routeExists(doc.Paths, m[1], m[2]) {
				t.Errorf("guide %s names %s %s, which this build does not serve", topic.name, m[1], m[2])
			}
		}
	}
	if seen < 8 {
		t.Errorf("only %d routes read from the guide; the matcher is probably broken", seen)
	}
}

// rowIDPatterns reads every doctor row id written in this package, in every file
// whatever its build tags: the windows and macOS rows are checked on Linux too.
// A part that is not a literal becomes "x".
func rowIDPatterns(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	var render func(e ast.Expr) string
	render = func(e ast.Expr) string {
		switch e := e.(type) {
		case *ast.BasicLit:
			s, err := strconv.Unquote(e.Value)
			if err != nil {
				return ""
			}
			return s
		case *ast.BinaryExpr:
			return render(e.X) + render(e.Y)
		case *ast.CallExpr: // fmt.Sprintf("humanProof.%d", n)
			if len(e.Args) > 0 {
				if lit, ok := e.Args[0].(*ast.BasicLit); ok {
					return strings.NewReplacer("%d", "1", "%s", "x").Replace(render(lit))
				}
			}
		}
		return "x"
	}
	add := func(e ast.Expr) {
		// A bare variable or field is an id written somewhere else; that literal
		// is read where it is (prefix+".reachable", "runtime.acp."+rt).
		switch e.(type) {
		case *ast.Ident, *ast.SelectorExpr:
			return
		}
		id := render(e)
		if rest, ok := strings.CutPrefix(id, "x."); ok {
			id = "peer.x." + rest // prefix is "peer."+machine
		}
		ids = append(ids, id)
	}
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CompositeLit:
				if typ, ok := n.Type.(*ast.Ident); !ok || typ.Name != "doctorRow" {
					return true
				}
				for _, el := range n.Elts {
					if kv, ok := el.(*ast.KeyValueExpr); ok {
						if k, ok := kv.Key.(*ast.Ident); ok && k.Name == "ID" {
							add(kv.Value)
						}
					}
				}
			case *ast.AssignStmt:
				for i, lhs := range n.Lhs {
					if sel, ok := lhs.(*ast.SelectorExpr); ok && sel.Sel.Name == "ID" && i < len(n.Rhs) {
						if x, ok := sel.X.(*ast.Ident); ok && x.Name == "row" {
							add(n.Rhs[i])
						}
					}
				}
			}
			return true
		})
	}
	// The runtime.acp rows are named through a variable (acp.go, checkACP).
	ids = append(ids, "runtime.acp.x", "runtime.acp.x.guard")
	return ids
}

// repairHeadings is the entry names of the repair topic, as a reader sees them.
// Backticks keep a name with <…> in it from being read as an HTML tag.
func repairHeadings(md string) map[string]bool {
	headings := map[string]bool{}
	for _, line := range strings.Split(md, "\n") {
		if h, ok := strings.CutPrefix(line, "### "); ok {
			headings[strings.Trim(h, "`")] = false
		}
	}
	return headings
}

// Every doctor row has its repair entry, and every entry has its row.
func TestEveryDoctorRowHasARepairEntry(t *testing.T) {
	md, ok := guideText("repair")
	if !ok {
		t.Fatal("no repair topic")
	}
	headings := repairHeadings(md)
	ids := rowIDPatterns(t)
	if len(ids) < 40 {
		t.Fatalf("only %d row ids read; the scan is broken", len(ids))
	}
	for _, id := range ids {
		entry := repairEntry(id)
		if _, ok := headings[entry]; !ok {
			t.Errorf("doctor row %q has no `### %s` entry in the repair guide", id, entry)
			continue
		}
		headings[entry] = true
	}
	for h, used := range headings {
		if !used {
			t.Errorf("repair entry %q matches no doctor row", h)
		}
	}
}

// A failing row names its entry, in text and in JSON; no other row does.
func TestDoctorFailingRowNamesItsRepairEntry(t *testing.T) {
	// No token and no principal table: token.source fails.
	env := map[string]string{"FLEET_RUNTIME": "stub", "FLEET_MACHINE": "m1"}
	code, out, _ := runDoctorTest(env, "--offline")
	if code != 1 || !strings.Contains(out, `repair: muster guide repair, entry "token.source"`) {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "FAIL") && strings.Contains(line, "repair:") {
			t.Errorf("a repair line reads as a FAIL row to the installer: %q", line)
		}
	}
	_, out, _ = runDoctorTest(env, "--offline", "--json")
	var doc struct{ Rows []doctorRow }
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatal(err)
	}
	md, _ := guideText("repair")
	for _, r := range doc.Rows {
		if (r.Status == statusFail) != (r.Repair != "") {
			t.Errorf("row %s is %s with repair %q", r.ID, r.Status, r.Repair)
		}
		if _, ok := repairHeadings(md)[r.Repair]; r.Repair != "" && !ok {
			t.Errorf("row %s names the entry %q, which the guide does not have", r.ID, r.Repair)
		}
	}
}

// muster #971: two messages outside this package send an operator to the guide,
// so the guide of the same build has to hold what they name.
func TestGuideHoldsWhatOtherMessagesName(t *testing.T) {
	md, _ := guideText("repair")
	if !strings.Contains(md, "\n## "+opencode.ReadyTimeoutPluginEntry+"\n") {
		t.Errorf("the repair guide has no %q entry, which the readiness timeout names", opencode.ReadyTimeoutPluginEntry)
	}
	raw, err := os.ReadFile("../../.github/downloads/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	named := regexp.MustCompile(`muster guide ([a-z-]+)`).FindAllStringSubmatch(string(raw), -1)
	if len(named) == 0 {
		t.Fatal("the installer names no guide topic; the put-back message should")
	}
	for _, m := range named {
		if _, ok := guideText(m[1]); !ok {
			t.Errorf("the installer names `muster guide %s`, which this build does not have", m[1])
		}
	}
}

func TestRunGuide(t *testing.T) {
	run := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		handled, code := runGuide(append([]string{"guide"}, args...), &out, &errb)
		if !handled {
			t.Fatal("guide was not handled")
		}
		return code, out.String(), errb.String()
	}
	code, out, _ := run()
	for _, topic := range []string{"setup", "repair", "api"} {
		if code != 0 || !strings.Contains(out, "muster guide "+topic) {
			t.Errorf("the topic list: %d\n%s", code, out)
		}
		c, md, errs := run(topic)
		if want, _ := guideText(topic); c != 0 || md != want || errs != "" {
			t.Errorf("guide %s: exit %d, %d bytes, stderr %q", topic, c, len(md), errs)
		}
		c, js, _ := run(topic, "--json")
		var doc struct{ Name, Markdown string }
		if err := json.Unmarshal([]byte(js), &doc); c != 0 || err != nil || doc.Name != topic || doc.Markdown != md {
			t.Errorf("guide %s --json: exit %d, %v", topic, c, err)
		}
	}
	code, out, _ = run("--json")
	var list struct{ Topics []struct{ Name string } }
	if err := json.Unmarshal([]byte(out), &list); code != 0 || err != nil || len(list.Topics) != len(guideTopics) {
		t.Errorf("guide --json: %d %v %s", code, err, out)
	}
	if code, out, errs := run("repiar"); code != 2 || out != "" || !strings.Contains(errs, `did you mean "repair"`) || strings.Count(errs, "\n") != 1 {
		t.Errorf("a mistyped topic: %d %q %q", code, out, errs)
	}
}

// Nothing waits for typing: only the commands a session's runtime starts read
// standard input, from a parent process.
func TestNoCommandReadsStandardInput(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fed := regexp.MustCompile(`runStatusLineRelay|runNextTurnHook|runPromptHook|keeper\.KeeperMain`)
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(raw), "\n") {
			if strings.Contains(line, "os.Stdin") && !(name == "main.go" && fed.MatchString(line)) {
				t.Errorf("%s:%d reads standard input: %s", name, i+1, strings.TrimSpace(line))
			}
		}
	}
}
