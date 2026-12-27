package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/futurelastic/muster/internal/grant"
)

// muster #745: every verb, through the real dispatcher of the real binary.

// runMuster starts this test binary as muster, in an empty folder with no
// FLEET_* setting and an empty HOME: what a computer with only the release has.
func runMuster(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, args...)
	home := t.TempDir()
	cmd.Dir = home
	cmd.Env = []string{asMainEnv + "=1", "HOME=" + home, "USERPROFILE=" + home, "SystemRoot=" + os.Getenv("SystemRoot"),
		"GORACE=atexit_sleep_ms=0"} // a race build otherwise waits a second on every exit
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err = cmd.Run()
	var exit *exec.ExitError
	switch {
	case ctx.Err() != nil:
		t.Fatalf("muster %s did not end", strings.Join(args, " "))
	case errors.As(err, &exit):
		code = exit.ExitCode()
	case err != nil:
		t.Fatal(err)
	}
	return code, out.String(), errb.String()
}

func TestEveryVerbHasHelpAndRefusesAnUnknownFlag(t *testing.T) {
	_, general, _ := runMuster(t, "--help")
	if !strings.HasPrefix(general, "usage: muster serve") {
		t.Fatalf("--help: %q", general)
	}
	for _, v := range cliVerbs {
		t.Run(v.path, func(t *testing.T) {
			t.Parallel()
			if v.kind == 0 {
				t.Error("the verb does not say whether it reads, writes or runs")
			}
			words := strings.Fields(v.path)
			code, out, errs := runMuster(t, append(words, "--help")...)
			if code != 0 || errs != "" || out == general {
				t.Fatalf("--help: exit %d, stderr %q\n%s", code, errs, out)
			}
			if first, _, _ := strings.Cut(out, "\n"); !strings.HasPrefix(first, "usage: muster "+v.path) {
				t.Errorf("the help is not this verb's: %q", first)
			}
			if !strings.Contains(out, "\nExample:\n  muster "+v.path) {
				t.Errorf("no example:\n%s", out)
			}

			// The refusal comes from the verb's own parser, so this also proves
			// the command reads its arguments through the registry.
			code, out, errs = runMuster(t, append(words, "--no-such-flag")...)
			if code != 2 || out != "" || strings.Count(errs, "\n") != 1 || !strings.Contains(errs, "--no-such-flag") || !strings.Contains(errs, "--help") {
				t.Errorf("unknown flag: exit %d, stdout %q, stderr %q", code, out, errs)
			}

			hasJSON := verbFlagSet(v, &cliFlags{}).Lookup("json") != nil
			if v.kind == cliReads && !hasJSON {
				t.Error("a command that reads has no --json")
			}
		})
	}
	for _, g := range cliGroups {
		t.Run(g.name, func(t *testing.T) {
			t.Parallel()
			code, out, errs := runMuster(t, g.name, "--help")
			if code != 0 || errs != "" || out == general || !strings.HasPrefix(out, "usage: muster "+g.name+" ") {
				t.Errorf("--help: exit %d, stderr %q\n%s", code, errs, out)
			}
			if code, again, _ := runMuster(t, g.name, "help"); code != 0 || again != out {
				t.Errorf("`help`: exit %d\n%s", code, again)
			}
			if code, _, errs := runMuster(t, g.name); code != 2 || strings.Count(errs, "\n") != 1 {
				t.Errorf("no subcommand: exit %d, %q", code, errs)
			}
		})
	}
}

// typo swaps two letters of a word, or drops one when the swap changes nothing.
func typo(word string) string {
	r := []rune(word)
	if len(r) > 2 && r[1] != r[2] {
		r[1], r[2] = r[2], r[1]
		return string(r)
	}
	return string(r[:len(r)-1])
}

func TestMistypedVerbNamesTheNearestOne(t *testing.T) {
	check := func(t *testing.T, args []string, want string) {
		t.Helper()
		code, out, errs := runMuster(t, args...)
		if code == 0 || out != "" || strings.Count(errs, "\n") >= 10 || !strings.Contains(errs, `did you mean "`+want+`"`) && !strings.Contains(errs, "did you mean "+want) {
			t.Errorf("muster %s: exit %d, stdout %q, stderr %q; want %q", strings.Join(args, " "), code, out, errs, want)
		}
	}
	for _, word := range topWords() {
		t.Run(word, func(t *testing.T) {
			t.Parallel()
			check(t, []string{typo(word)}, "muster "+word)
		})
	}
	for _, g := range cliGroups {
		for _, sub := range subVerbs(g.name) {
			t.Run(g.name+" "+sub, func(t *testing.T) {
				t.Parallel()
				check(t, []string{g.name, typo(sub)}, "muster "+g.name+" "+sub)
			})
		}
	}
	t.Run("a flag", func(t *testing.T) { check(t, []string{"doctor", "--ofline"}, "--offline?") })
}

func TestInternalVerbsAreNeverOffered(t *testing.T) {
	for _, internal := range []string{"__keeper", "statusline-relay", "next-turn-hook", "prompt-hook"} {
		if slices.Contains(topWords(), internal) {
			t.Errorf("%s is in the registry", internal)
		}
		if strings.Contains(usageTop(), internal) {
			t.Errorf("%s is in the usage", internal)
		}
	}
	for _, word := range topWords() {
		if !strings.Contains(usageTop(), "muster "+word) {
			t.Errorf("usageTop() does not name %s", word)
		}
	}
}

// The guide is the point of the release-only computer: it prints with nothing
// configured.
func TestGuidePrintsOnAComputerWithOnlyTheBinary(t *testing.T) {
	for _, topic := range []string{"setup", "repair", "api"} {
		code, out, errs := runMuster(t, "guide", topic)
		if want, _ := guideText(topic); code != 0 || errs != "" || out != want {
			t.Errorf("guide %s: exit %d, stderr %q", topic, code, errs)
		}
	}
}

// `principal add --help` used to enrol a principal named "--help".
func TestHelpRunsNothing(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(cfg, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FLEET_CONFIG", cfg)
	handled, err := runPrincipal([]string{"principal", "add", "--help", "--grants=read"})
	if !handled || err != nil {
		t.Fatalf("handled=%v err=%v", handled, err)
	}
	if raw, _ := os.ReadFile(cfg); string(raw) != "{}" {
		t.Errorf("help wrote the config: %s", raw)
	}
}

func TestParseVerbTakesFlagsAndArgumentsInAnyOrder(t *testing.T) {
	var help bytes.Buffer
	for _, args := range [][]string{
		{"viewer", "--grants=read", "--config", "c.json"},
		{"--grants", "read", "viewer", "--config=c.json"},
		{"--config=c.json", "--grants=read", "--", "viewer"},
	} {
		p, done, err := parseVerb("principal add", args, &help)
		if done || err != nil || p.Grants != "read" || p.Config != "c.json" || !slices.Equal(p.pos, []string{"viewer"}) {
			t.Errorf("%v: %+v done=%v err=%v", args, p, done, err)
		}
	}
	if _, _, err := parseVerb("principal add", []string{"--grnts=read"}, &help); err == nil || !isUsage(err) ||
		!strings.Contains(err.Error(), "did you mean --grants?") {
		t.Errorf("a near flag: %v", err)
	}
	if _, _, err := parseVerb("principal add", []string{"--config"}, &help); err == nil || !strings.Contains(err.Error(), "--config") {
		t.Errorf("a flag with no value: %v", err)
	}
}

// The reading commands answer --json with the fields a script needs, and never a
// secret.
func TestReadingCommandsAnswerJSON(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.json")
	const secret = "s3cret-token-value-that-must-not-appear"
	if err := os.WriteFile(cfg, []byte(`{"principals":[{"name":"viewer","token":"`+secret+`","grants":["read"]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	decode := func(t *testing.T, raw string, into any) {
		t.Helper()
		if strings.Contains(raw, secret) {
			t.Fatalf("a token in the output: %s", raw)
		}
		if err := json.Unmarshal([]byte(raw), into); err != nil {
			t.Fatalf("not JSON: %v\n%s", err, raw)
		}
	}

	t.Run("principal list", func(t *testing.T) {
		var out bytes.Buffer
		if err := listPrincipals(cfg, true, &out); err != nil {
			t.Fatal(err)
		}
		var doc struct{ Principals []principalEntry }
		decode(t, out.String(), &doc)
		if len(doc.Principals) != 1 || doc.Principals[0].Name != "viewer" || doc.Principals[0].Auth != "token" {
			t.Errorf("%s", out.String())
		}
	})
	t.Run("human-proof list", func(t *testing.T) {
		var out bytes.Buffer
		if err := listTrust(cfg, true, &out); err != nil {
			t.Fatal(err)
		}
		var doc struct{ Trust []trustedList }
		decode(t, out.String(), &doc)
		if doc.Trust == nil || len(doc.Trust) != 0 {
			t.Errorf("no list trusted: %s", out.String())
		}
	})
	t.Run("key show", func(t *testing.T) {
		state := t.TempDir()
		var out, errb bytes.Buffer
		getenv := func(string) string { return "" }
		if _, code := runKey([]string{"key", "init", "--state-dir=" + state}, getenv, &out, &errb); code != 0 {
			t.Fatal(errb.String())
		}
		public := strings.TrimSpace(out.String())
		out.Reset()
		if _, code := runKey([]string{"key", "show", "--json", "--state-dir", state}, getenv, &out, &errb); code != 0 {
			t.Fatal(errb.String())
		}
		var doc struct{ PublicKey, Fingerprint string }
		decode(t, out.String(), &doc)
		if doc.PublicKey != public || doc.Fingerprint == "" {
			t.Errorf("%s", out.String())
		}
	})
	t.Run("machine-list show and verify", func(t *testing.T) {
		work := t.TempDir()
		key, draft, list := filepath.Join(work, "owner.key"), filepath.Join(work, "draft.json"), filepath.Join(work, "list.json")
		run := func(args ...string) (int, string, string) {
			var out, errb bytes.Buffer
			_, code := runMachineList(append([]string{"machine-list"}, args...), func(string) string { return "" }, &out, &errb)
			return code, out.String(), errb.String()
		}
		code, public, errs := run("keygen", "--out="+key)
		if code != 0 {
			t.Fatal(errs)
		}
		public = strings.TrimSpace(public)
		if code, _, errs := run("create", "--fleet=f1", "--key="+key, "--out="+draft); code != 0 {
			t.Fatal(errs)
		}
		if code, _, errs := run("sign", "--in="+draft, "--key="+key, "--out="+list); code != 0 {
			t.Fatal(errs)
		}
		code, out, _ := run("show", list, "--json")
		var shown struct {
			Signature struct{ Status string }
			SignedBy  struct{ PublicKey string }
			Document  struct{ Fleet string }
		}
		decode(t, out, &shown)
		if code != 0 || shown.Signature.Status != "not-verified" || shown.Document.Fleet != "f1" || shown.SignedBy.PublicKey != public {
			t.Errorf("show: %d %s", code, out)
		}
		code, out, errs = run("verify", list, "--fleet=f1", "--signer="+public, "--json")
		var verified struct {
			Verified bool
			Fleet    string
		}
		decode(t, out, &verified)
		if code != 0 || !verified.Verified || verified.Fleet != "f1" {
			t.Errorf("verify: %d %s %s", code, out, errs)
		}
	})
	t.Run("grant status", func(t *testing.T) {
		state := t.TempDir()
		code, out, _ := grantRun(t, state, nil, "status", "--json")
		var doc grantReport
		decode(t, out, &doc)
		if code != 1 || doc.Status != "absent" {
			t.Errorf("signed out: %d %s", code, out)
		}
		if _, err := grant.NewStore(state).Replace(grant.Grant{Refresh: secret, Access: secret + "-access",
			ExpiresAtMs: time.Now().Add(time.Hour).UnixMilli(), SignedInAtMs: time.Now().UnixMilli()}); err != nil {
			t.Fatal(err)
		}
		code, out, _ = grantRun(t, state, nil, "status", "--json")
		doc = grantReport{}
		decode(t, out, &doc)
		if code != 0 || doc.Status != "ok" || doc.ExpiresAt == "" {
			t.Errorf("signed in: %d %s", code, out)
		}
	})
	t.Run("service status", func(t *testing.T) {
		f := newSvcFixture(t, "linux")
		var out, errb bytes.Buffer
		f.env.Out, f.env.Err = &out, &errb
		code := runServiceWith(context.Background(), f.env, []string{"status", "--json"})
		var doc svcStatusReport
		decode(t, out.String(), &doc)
		if code != 1 || doc.Installed || doc.OK {
			t.Errorf("not installed: %d %s", code, out.String())
		}
	})
	t.Run("version and help", func(t *testing.T) {
		for _, args := range [][]string{{"version", "--json"}, {"help", "--json"}} {
			code, out, errs := runMuster(t, args...)
			var doc map[string]any
			decode(t, out, &doc)
			if code != 0 || errs != "" || len(doc) == 0 {
				t.Errorf("%v: %d %q %q", args, code, out, errs)
			}
		}
	})
}
