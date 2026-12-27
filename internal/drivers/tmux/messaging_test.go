package tmux

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/sandbox"
	"github.com/futurelastic/muster/internal/sessioncred"
	"github.com/futurelastic/muster/internal/state"
)

const testMessagingURL = "http://127.0.0.1:4321/v1/mcp"

func messagingDriver(t *testing.T, url *string, extra ...Option) (*Driver, *fakeMux, *state.Store, *sessioncred.Store) {
	t.Helper()
	st, creds := credentialStoreForTest(t)
	f := twoSessions()
	opts := []Option{
		withExec(f.exec),
		withNonce(func() string { return testNonce }),
		WithState(st),
		WithSessionCredentials(creds),
		WithMessagingTool(func() string { return *url }),
	}
	return New("testbox", append(opts, extra...)...), f, st, creds
}

// valuesOf returns what follows each occurrence of flag.
func valuesOf(argv []string, flag string) []string {
	var out []string
	for i := 0; i < len(argv)-1; i++ {
		if argv[i] == flag {
			out = append(out, argv[i+1])
		}
	}
	return out
}

type mcpFile struct {
	McpServers map[string]struct {
		Type          string `json:"type"`
		URL           string `json:"url"`
		HeadersHelper string `json:"headersHelper"`
	} `json:"mcpServers"`
}

// A create is given the tool after its own configuration, with a rule that lets
// its calls run unasked, and nothing on the command line holds the credential.
func TestCreateNamesTheMessagingToolAfterItsOwnConfiguration(t *testing.T) {
	url := testMessagingURL
	d, f, _, creds := messagingDriver(t, &url)
	own := filepath.Join(t.TempDir(), "own.json")
	if err := os.WriteFile(own, []byte(`{"mcpServers":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, resume := range map[string]string{"created": "", "resumed": "0b9f9f0e-0000-4000-8000-000000000000"} {
		t.Run(name, func(t *testing.T) {
			f.mu.Lock()
			f.calls = nil
			f.mu.Unlock()
			sess, err := d.Create(context.Background(), testCaller, "k-"+name, fleet.SessionSpec{
				Cwd: "/w", Name: name, Resume: resume, McpConfig: []fleet.AbsolutePath{fleet.AbsolutePath(own)},
			})
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			argv := launchArgv(t, f)
			configs := valuesOf(argv, "--mcp-config")
			if len(configs) != 2 || configs[0] != own {
				t.Fatalf("--mcp-config = %q, want the create's own file and then the tool", configs)
			}
			var cfg mcpFile
			if err := json.Unmarshal([]byte(configs[1]), &cfg); err != nil {
				t.Fatalf("the tool's configuration is not JSON: %v", err)
			}
			server, ok := cfg.McpServers[messagingName]
			if !ok || len(cfg.McpServers) != 1 || server.Type != "http" || server.URL != testMessagingURL {
				t.Fatalf("tool configuration = %q", configs[1])
			}
			if got := valuesOf(argv, "--allowedTools"); !slices.Equal(got, []string{"mcp__" + messagingName}) {
				t.Fatalf("--allowedTools = %q", got)
			}
			if !slices.Contains(argv, loopbackExemptScript) {
				t.Fatal("the agent is not started through the loopback exemption")
			}

			// The helper, run by a real shell as the agent runs it, sends this
			// session's own token — which is in no argument of any call.
			out, err := exec.Command(shellForTest(t), "-c", server.HeadersHelper).Output()
			if err != nil {
				t.Fatalf("headersHelper: %v", err)
			}
			var headers map[string]string
			if err := json.Unmarshal(out, &headers); err != nil {
				t.Fatalf("headersHelper printed %q: %v", out, err)
			}
			token, ok := strings.CutPrefix(headers["Authorization"], "Bearer ")
			if !ok || token == "" {
				t.Fatalf("Authorization = %q", headers["Authorization"])
			}
			if id, ok := creds.Lookup(token); !ok || id.ID != sess.ID {
				t.Fatalf("the helper's token is %+v (%v), want the session's own", id, ok)
			}
			for _, call := range f.callsSnapshot() {
				for _, arg := range call {
					if strings.Contains(arg, token) {
						t.Fatalf("an argument carries the token: %q", arg)
					}
				}
			}
			mark, ok := creds.ToolOf(d.runtime, sess.ID, time.Now())
			if !ok || mark.URL != testMessagingURL || mark.Absent != "" || mark.Connected {
				t.Fatalf("record = %+v (%v)", mark, ok)
			}
		})
	}
}

func TestCreateWithoutTheMessagingToolSaysWhy(t *testing.T) {
	for name, c := range map[string]struct {
		url    string
		extra  []Option
		reason string
	}{
		"no address":  {url: "", reason: messagingNoAddress},
		"own command": {url: testMessagingURL, extra: []Option{WithCommandBuilder(claudeCodeCommand)}, reason: messagingOwnArgv},
	} {
		t.Run(name, func(t *testing.T) {
			url := c.url
			d, f, _, creds := messagingDriver(t, &url, c.extra...)
			sess, err := d.Create(context.Background(), testCaller, "k", fleet.SessionSpec{Cwd: "/w", Name: "n"})
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			argv := launchArgv(t, f)
			if len(valuesOf(argv, "--mcp-config"))+len(valuesOf(argv, "--allowedTools")) != 0 || slices.Contains(argv, loopbackExemptScript) {
				t.Fatalf("a session without the tool was given something of it: %q", argv)
			}
			if mark, ok := creds.ToolOf(d.runtime, sess.ID, time.Now()); !ok || mark.Absent != c.reason {
				t.Fatalf("record = %+v (%v), want absent: %s", mark, ok, c.reason)
			}
		})
	}
}

// A closed network closes loopback on Linux only.
func TestAClosedSandboxHasTheToolOnlyWhereLoopbackStaysOpen(t *testing.T) {
	url := testMessagingURL
	d, _, _, creds := messagingDriver(t, &url)
	p, err := creds.Mint(d.runtime)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Drop()
	for _, c := range []struct {
		network   fleet.SandboxNetwork
		mechanism string
		given     bool
	}{
		{fleet.SandboxNetworkClosed, sandbox.MechanismLinux, false},
		{fleet.SandboxNetworkClosed, sandbox.Mechanism, true},
		{fleet.SandboxNetworkOpen, sandbox.MechanismLinux, true},
		{"", sandbox.MechanismLinux, true},
	} {
		args, mark, err := d.messagingFor(fleet.SessionSpec{Sandbox: &fleet.SandboxSpec{Network: c.network}}, c.mechanism, p)
		if err != nil {
			t.Fatal(err)
		}
		if got := len(args) > 0; got != c.given || (c.given && mark.URL == "") || (!c.given && mark.Absent != messagingClosed) {
			t.Errorf("%s under %s: args=%d mark=%+v, want given=%v", c.network, c.mechanism, len(args), mark, c.given)
		}
	}
}

// A driver nobody gave the tool to, or that mints no credential, changes nothing.
func TestCreateWithNoCredentialOrNoToolAddsNothing(t *testing.T) {
	for name, opts := range map[string][]Option{
		"no tool":       nil,
		"no credential": {WithMessagingTool(func() string { return testMessagingURL })},
	} {
		t.Run(name, func(t *testing.T) {
			f := twoSessions()
			d := New("testbox", append([]Option{withExec(f.exec), withNonce(func() string { return testNonce })}, opts...)...)
			if _, err := d.Create(context.Background(), testCaller, "k", fleet.SessionSpec{Cwd: "/w", Name: "n"}); err != nil {
				t.Fatalf("Create: %v", err)
			}
			argv := launchArgv(t, f)
			if len(valuesOf(argv, "--mcp-config")) != 0 || slices.Contains(argv, loopbackExemptScript) {
				t.Fatalf("argv = %q", argv)
			}
			got := d.messagingToolOf("n", time.Now())
			if len(opts) == 0 && got != nil {
				t.Fatalf("a driver with no tool says %+v", got)
			}
			if len(opts) > 0 && (got == nil || got.Reason != messagingNoFeature) {
				t.Fatalf("state = %+v, want %s", got, messagingNoFeature)
			}
		})
	}
}

// What a listing and a single read say of the tool follows the record.
func TestStateSaysWhetherTheSessionHasTheMessagingTool(t *testing.T) {
	url := testMessagingURL
	d, _, _, creds := messagingDriver(t, &url)
	p, err := creds.Mint(d.runtime)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Bind("beta"); err != nil {
		t.Fatal(err)
	}
	p.NoteTool(sessioncred.ToolMark{URL: testMessagingURL})
	p.Keep()
	raw, err := os.ReadFile(p.Path())
	if err != nil {
		t.Fatal(err)
	}

	read := func(want fleet.MessagingTool) {
		t.Helper()
		list, err := d.List(context.Background(), testCaller, driver.ListFilter{})
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range list.Items() {
			expect := fleet.MessagingTool{Reason: messagingNotGiven}
			if s.ID == "beta" {
				expect = want
			}
			if got := s.State.MessagingTool; got == nil || *got != expect {
				t.Errorf("List: %s = %+v, want %+v", s.ID, got, expect)
			}
		}
		st, err := d.State(context.Background(), testCaller, fleet.SessionRef{Machine: "testbox", ID: "beta"})
		if err != nil {
			t.Fatal(err)
		}
		if st.MessagingTool == nil || *st.MessagingTool != want {
			t.Errorf("State = %+v, want %+v", st.MessagingTool, want)
		}
	}
	read(fleet.MessagingTool{Reason: messagingPending})
	creds.ToolConnected(strings.TrimSpace(string(raw)))
	read(fleet.MessagingTool{Available: true})
	url = "http://127.0.0.1:9/v1/mcp"
	read(fleet.MessagingTool{Reason: messagingMoved})
}

// The script that keeps the tool's loopback calls away from a proxy, run by a
// real shell.
func TestTheLoopbackExemption(t *testing.T) {
	sh := shellForTest(t)
	const loopback = "127.0.0.1,localhost,::1"
	for name, c := range map[string]struct {
		env  []string
		want string
	}{
		"no proxy":           {want: "|"},
		"a proxy":            {env: []string{"HTTP_PROXY=http://p:1"}, want: loopback + "|" + loopback},
		"a lower-case proxy": {env: []string{"https_proxy=http://p:1"}, want: loopback + "|" + loopback},
		"both lists": {env: []string{"ALL_PROXY=p", "NO_PROXY=a.test", "no_proxy=b.test"},
			want: "a.test,b.test," + loopback + "|a.test,b.test," + loopback},
		"everything exempt": {env: []string{"HTTP_PROXY=p", "NO_PROXY=*"}, want: "*|"},
	} {
		argv := exemptLoopback([]string{sh, "-c", `printf '%s|%s|%s' "$NO_PROXY" "$no_proxy" "$1"`, "x", "an argument, kept"})
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, c.env...)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := string(out); got != c.want+"|an argument, kept" {
			t.Errorf("%s: got %q, want %q", name, got, c.want+"|an argument, kept")
		}
	}
}
