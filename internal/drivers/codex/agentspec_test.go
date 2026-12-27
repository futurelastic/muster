//go:build linux || darwin

package codex

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/createpolicy"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/service"
	"github.com/futurelastic/muster/internal/sessionenv"
)

// Agent definitions, with the real keeper and the real sandbox. What the real server does
// with the text, on a start, a resume and a compaction, is in ADR 901 (measured).

// aHome is a knowledge home with one line in its index.
func aHome(t *testing.T) (home, index string) {
	t.Helper()
	home = t.TempDir()
	index = filepath.Join(home, "MEMORY.md")
	must(t, os.WriteFile(index, []byte("- the harbour master is called Ines\n"), 0o600))
	return home, index
}

func knows(home, index string) *fleet.AgentKnowledge {
	return &fleet.AgentKnowledge{Home: fleet.AbsolutePath(home), Index: fleet.AbsolutePath(index)}
}

// instructed is the developer instructions the newest thread was started with.
func instructed(t *testing.T, cwd string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(cwd, threadFile))
	must(t, err)
	var p struct{ DeveloperInstructions string }
	must(t, json.Unmarshal(raw, &p))
	return p.DeveloperInstructions
}

func TestSession_AnAgentDefinition(t *testing.T) {
	for name, down := range map[string]bool{"its server is killed": false, "and the service was down": true} {
		t.Run(name, func(t *testing.T) {
			home, index := aHome(t)
			notes := write(t, "The ticket is 12.\n")
			a := turnRig(t, func(c *Config, spec *fleet.SessionSpec) {
				c.SessionEnv = []sessionenv.Entry{
					{Name: "FOR_THE_PILOT", FromFile: write(t, "pilots-value"), AppliesTo: sessionenv.Scope{Agents: []string{"pilot"}}},
					{Name: "FOR_ANOTHER", FromFile: write(t, "anothers-value"), AppliesTo: sessionenv.Scope{Agents: []string{"another"}}}}
				spec.ContextRef, spec.Model = fleet.AbsolutePath(notes), "gpt-6-luna" // the service puts the definition's model there
				spec.AgentSpec = &fleet.AgentSpec{Name: "pilot", Description: "brings ships in", Prompt: "You are a pilot.\n",
					Instructions: []string{"Rule one.", "Rule two."}, Knowledge: knows(home, index), Model: "gpt-6-luna",
					Commands: []fleet.AgentCommand{{Name: "tide", Prompt: "Say how high the water is."}}}
			})
			text := instructed(t, a.cwd)
			at := 0
			for _, part := range []string{"You are the agent `pilot`. brings ships in\n\n", "You are a pilot.\n\n", "Rule one.\n\n", "Rule two.\n\n",
				"## /tide\n\nSay how high the water is.\n\n", "Your memory home is `" + home + "`. This session may read files there.",
				"- the harbour master is called Ines\n\n", "The ticket is 12."} {
				i := strings.Index(text[at:], part)
				if i < 0 {
					t.Fatalf("the instructions lack %q, or have it too early:\n%s", part, text)
				}
				at += i + len(part)
			}
			check := func(when string) {
				t.Helper()
				if got := instructed(t, a.cwd); got != text {
					t.Errorf("%s the instructions are\n%s\nwant\n%s", when, got, text)
				}
				for agent, want := range map[fleet.AgentId]int{"": 1, "pilot": 1, "another": 0} {
					got, err := a.d.List(t.Context(), fleet.Request{}, driver.ListFilter{Agent: agent})
					must(t, err)
					if len(got.Items()) != want || want == 1 && got.Items()[0].Agent != "pilot" {
						t.Errorf("%s the list for the agent %q has %+v", when, agent, got.Items())
					}
				}
				starts := a.r.startsIn(a.cwd)
				if env := starts[len(starts)-1].Env; !slices.Contains(env, "FOR_THE_PILOT=pilots-value") || strings.Contains(fmt.Sprint(env), "anothers-value") {
					t.Errorf("%s the environment is %v", when, env)
				}
				a.guarded()
				if got := tool(t, a.cwd, "cat "+index); !strings.Contains(got, "harbour master") {
					t.Errorf("%s the home cannot be read: %q", when, got)
				}
				_ = tool(t, a.cwd, "echo x > "+home+"/new")
				if thereIs(filepath.Join(home, "new")) {
					t.Errorf("%s the home can be written", when)
				}
			}
			if a.s.Agent != "pilot" {
				t.Errorf("the create answered the agent %q", a.s.Agent)
			}
			check("at first")
			a.sent("/tide today", fleet.OutcomeSubmitted) // as it is: no command of the driver
			if len(a.asked("/tide today")) != 1 {
				t.Errorf("the model read %v", a.lines(modelFile))
			}
			a.reads(fleet.StatusIdle)

			// What the files say by now is for the next session.
			must(t, os.WriteFile(index, []byte("- the harbour master is called Olga\n"), 0o600))
			must(t, os.Remove(notes))
			server := a.server()
			if down {
				a.down()
			}
			a.killServer()
			if down {
				a.ended()
				a.up()
			}
			a.runs(server)
			check("after the resume")
			a.sent("again", fleet.OutcomeSubmitted)
			if last := a.lines(linesFile); !strings.Contains(last[len(last)-1], `"model":"gpt-6-luna"`) {
				t.Errorf("the turn after the resume was started with %s", last[len(last)-1])
			}
		})
	}
}

// Without a contextRef the record still says that there is a text, so that also a build
// that knows no definitions looks for it.
func TestResume_ADefinitionThatIsGone(t *testing.T) {
	a := turnRig(t, func(_ *Config, spec *fleet.SessionSpec) {
		spec.AgentSpec = &fleet.AgentSpec{Name: "pilot", Prompt: "You are a pilot."}
	})
	if start := a.held().record().Start; start.ContextRef != definitionOnly || start.ContextDigest == "" || start.Agent != "pilot" {
		t.Errorf("the record says %+v", start)
	}
	a.sent("one", fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	a.down()
	a.killServer()
	must(t, os.Remove(filepath.Join(a.d.sessionDir(a.held().key), contextName)))
	a.up()
	a.waits(fleet.StatusDead, "agentSpec")
	if a.started() != 1 {
		t.Errorf("a server was started %d times", a.started())
	}
}

// The index is read by the service, which is not confined, for a session that is.
func TestCreate_TheIndexOfADefinition(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	addAccount(t, r, d, "one@example.test")
	secret := write(t, "a secret of somebody else")
	replace := func(link func(index string) error) func(home, index string) {
		return func(_, index string) {
			must(t, os.Remove(index))
			must(t, link(index))
		}
	}
	for name, tc := range map[string]struct {
		change func(home, index string)
		say    string
	}{
		"a link out of the home": {replace(func(i string) error { return os.Symlink(secret, i) }), "outside what the session may read"},
		"a link to a sign-in": {replace(func(i string) error {
			return os.Symlink(filepath.Join(r.state, folderName, registerName+".json"), i)
		}), "state directory"},
		"a pipe":     {replace(func(i string) error { return syscall.Mkfifo(i, 0o600) }), "not a regular file"},
		"missing":    {replace(func(string) error { return nil }), "cannot be read"},
		"too large":  {func(_, i string) { must(t, os.Truncate(i, fleet.AgentKnowledgeMaxIndexBytes+1)) }, "larger than"},
		"not a text": {func(_, i string) { must(t, os.WriteFile(i, []byte("a\xff"), 0o600)) }, "UTF-8"},
		"a link inside the home": {func(home, i string) {
			must(t, os.Rename(i, filepath.Join(home, "real")))
			must(t, os.Symlink("real", i))
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			home, index := aHome(t)
			tc.change(home, index)
			spec := in(t.TempDir())
			spec.AgentSpec = &fleet.AgentSpec{Name: "pilot", Knowledge: knows(home, index)}
			s, err := create(d, spec)
			if tc.say == "" {
				must(t, err)
				if got := instructed(t, string(spec.Cwd)); !strings.Contains(got, "harbour master") {
					t.Errorf("the instructions are %q", got)
				}
				mustClose(t, d, s)
				return
			}
			if kind, _, _ := kindOf(err); kind != fleet.ErrorInvalid || !strings.Contains(fmt.Sprint(err), "agentSpec.knowledge.index") ||
				!strings.Contains(fmt.Sprint(err), tc.say) || strings.Contains(fmt.Sprint(err), "a secret") {
				t.Errorf("refused with %v", err)
			}
			r.nothingLeft(d, "the refusal")
		})
	}
}

func TestRoutes_AnAgentDefinition(t *testing.T) {
	r, cfg := sessionRig(t)
	svc := service.New("testbox")
	must(t, svc.SetCreatePolicy(createpolicy.Policy{{AppliesTo: sessionenv.Scope{Agents: []string{"raised"}}, Access: fleet.AgentAccessAllow},
		{AppliesTo: sessionenv.Scope{Agents: []string{"boxed"}}, Sandbox: &createpolicy.SandboxRule{Mode: createpolicy.SandboxDefault}}}))
	c := serveAs(t, cfg, svc)
	c.signIn(r, "one@example.test")
	caps := c.row().Capabilities
	if caps.SupportsAgentSpec == nil || !*caps.SupportsAgentSpec || caps.AgentSpecParts == nil || *caps.AgentSpecParts != (fleet.AgentSpecParts{Commands: true}) ||
		!caps.ReportsAgent || caps.SupportsPin.Agent {
		t.Errorf("the row declares %+v, parts %+v", caps, caps.AgentSpecParts)
	}
	const path = "/v1/machines/testbox/sessions"
	body := func(cwd, rest string) string { return fmt.Sprintf(`{"cwd":%q,"runtime":"codex",%s}`, cwd, rest) }
	for name, tc := range map[string]struct {
		body   string
		want   int
		reason string
		say    string
	}{
		"a tool server": {`"sandbox":{},"agentSpec":{"name":"pilot","mcpServers":["notes"]}`, 501, fleet.ReasonAgentSpecUnsupported, "agentSpec.mcpServers"},
		"a plugin":      {`"sandbox":{},"agentSpec":{"name":"pilot","plugins":["notes"]}`, 501, "", "agentSpec.plugins"},
		"no sandbox":    {`"agentSpec":{"name":"pilot"}`, 501, "", "sandbox"},
		"access allow":  {`"agentSpec":{"name":"pilot","access":"allow"}`, 501, "", "`allow`"},
		"access allow, set by the machine's policy": {`"agentSpec":{"name":"raised"}`, 501, "", "`allow`"},
		"access ask":                {`"agentSpec":{"name":"pilot","access":"ask"}`, 501, "", "without `access`"},
		"an unknown model":          {`"sandbox":{},"agentSpec":{"name":"pilot","model":"gpt-0"}`, 400, "", "gpt-0"},
		"an agent by name":          {`"sandbox":{},"agent":"pilot"`, 501, "", `"agent"`},
		"an agent and a definition": {`"sandbox":{},"agent":"pilot","agentSpec":{"name":"pilot"}`, 400, "", "mutually exclusive"},
	} {
		t.Run(name, func(t *testing.T) {
			var e fleet.Error
			cwd := t.TempDir()
			c.call("POST", path, body(cwd, tc.body), tc.want, &e)
			if e.Reason != tc.reason || !strings.Contains(e.Message, tc.say) {
				t.Errorf("refused with %+v", e)
			}
			if a := c.accounts()[0]; *a.SeatsFree != 1 || *a.Sessions != 0 {
				t.Errorf("a seat is taken: %+v", a)
			}
			if name != "an unknown model" && len(r.startsIn(cwd)) != 0 { // the server itself is asked for its models
				t.Error("a server was started")
			}
		})
	}

	home, index := aHome(t)
	cwd := t.TempDir()
	var s fleet.Session
	c.call("POST", path, body(cwd, fmt.Sprintf(`"agentSpec":{"name":"pilot","access":"sandboxed","model":"gpt-6-luna","knowledge":{"home":%q,"index":%q,"write":true}}`, home, index)), 201, &s)
	if s.Agent != "pilot" || s.State.Sandbox == nil || s.State.PermissionMode != fleet.PermissionModeBypass {
		t.Errorf("the create answered %+v", s)
	}
	if got := instructed(t, cwd); !strings.Contains(got, "harbour master") || !strings.Contains(got, "may read and write") {
		t.Errorf("the instructions are %q", got)
	}
	if got := tool(t, cwd, "echo learnt > "+home+"/new && cat "+home+"/new"); got != "learnt\n" {
		t.Errorf("a write to the home answered %q", got)
	}
	if got := tool(t, cwd, "echo DENYME"); !strings.Contains(got, "refused") {
		t.Errorf("a denied call answered %q", got)
	}
	var list fleet.Collection[fleet.Session]
	c.call("GET", "/v1/sessions?agent=pilot", "", 200, &list)
	if len(list.Items()) != 1 {
		t.Errorf("the agent's sessions are %+v", list.Items())
	}
	c.call("DELETE", path+"/"+s.ID, "", 202, nil)

	// `ask` has the sandbox the machine gives this agent.
	c.call("POST", path, body(t.TempDir(), `"agentSpec":{"name":"boxed","access":"ask"}`), 201, &s)
	if s.Agent != "boxed" || s.State.Sandbox == nil || s.State.PermissionMode != fleet.PermissionModeDefault {
		t.Errorf("the create answered %+v", s)
	}
	c.call("DELETE", path+"/"+s.ID, "", 202, nil)
	r.nothingRuns("the close")
}
