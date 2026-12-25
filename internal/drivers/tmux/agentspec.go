package tmux

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/agentdef"
)

// A portable agent definition on a create (muster #509).
//
// `agentSpec` is a definition the create carries, where `agent` names one the
// runtime must already know. For the default agent CLI this driver renders it as a
// PLUGIN directory for that session only and starts the CLI with `--plugin-dir`
// pointing at it. The CLI's own help says what that flag is for: it loads a plugin
// "for this session only", so nothing is written into the user's own configuration
// (`~/.claude/agents`) or the project's, and a definition cannot outlive its
// session or be seen by another.
//
// # Why a plugin and not the flag that takes the definition inline
//
// `--agents` takes a JSON object on the command line, so the prompt would sit in an
// argv any process on the machine can read — exactly what §5.3 forbids for
// contextRef, and what a prompt carries as much as any context does. The plugin
// route puts the text in an owner-only file and only the file's path on the command
// line. Measured on the CLI this was written against: the agent defined that way
// answers as its prompt says, honours the model in its definition, loads under
// `--setting-sources project --strict-mcp-config` (isolateConfiguration), and comes
// back unchanged under `--resume`.
//
// # The name the CLI is given, and the name that is reported
//
// The agent is passed to `--agent` in the plugin's own namespace
// (`muster-session:<name>`). A bare name could resolve to an agent of the same name
// in the user's configuration or the project, and a session that runs as somebody
// else's persona under the name it asked for is the failure this avoids. The
// namespace is this driver's own and never reaches a caller: the agent a listing
// reports is the definition's name (agentFromArgs strips the prefix), and the
// create's own pin (spec.Agent) is that name too.
//
// # The knowledge index
//
// It is read from the caller's file when the session is created and rendered into
// the agent's definition, under a note naming the home, so a running session keeps
// what it started with and an edit to the index reaches the next session, never one
// in progress. A file that cannot be used refuses the create with the reason. The
// home is added to the directories the CLI may use (`--add-dir`), and to the
// sandbox's read (or write) grant when the session is confined.
//
// # What it does not do
//
// Nothing is kept for a resume: a client that resumes a conversation sends the
// definition again, and no prompt text is stored anywhere but the session's own
// directory, which is removed with the session.

const (
	// agentSpecPlugin is the plugin's name, and so the namespace of its agent. It is
	// this driver's: a create's own `agent` that spells it is read as the plugin's.
	agentSpecPlugin = "muster-session"
	// agentSpecDirName is where the plugin directories live, under the state directory.
	agentSpecDirName = "agentspec"
)

// agentSpecRef is the reference the CLI is given for a definition's agent.
func agentSpecRef(name string) string { return agentSpecPlugin + ":" + name }

// stripAgentSpecNamespace is agentSpecRef reversed, for reporting: the agent a
// session runs as is the definition's name, not the namespace this driver gave it.
func stripAgentSpecNamespace(agent string) string {
	return strings.TrimPrefix(agent, agentSpecPlugin+":")
}

// agentSpecRoot is where the plugin directories live, or why this driver has none.
func (d *Driver) agentSpecRoot() (string, string) {
	if d.store == nil || d.store.Dir() == "" {
		return "", "this driver has no state directory to hold a session's agent definition"
	}
	return filepath.Join(d.store.Dir(), agentSpecDirName), ""
}

// supportsAgentSpec is whether this driver can translate a definition: only the
// default builder is known to pass `--plugin-dir` (the same reason
// IsolatesConfiguration is gated on it), and there must be a state directory to
// render it into.
func (d *Driver) supportsAgentSpec() bool {
	_, why := d.agentSpecRoot()
	return d.buildsClaudeArgv && why == ""
}

// checkAgentSpec is the driver's own refusal, made before any side effect, of what
// it cannot or must not translate. The service refuses most of these first; a
// driver's Create is a public method, so it checks again.
func (d *Driver) checkAgentSpec(spec fleet.SessionSpec) error {
	a := spec.AgentSpec
	if a == nil {
		return nil
	}
	if !d.supportsAgentSpec() {
		why := "its command line is built by a replacement builder that is not known to pass the flag that loads one"
		if _, w := d.agentSpecRoot(); w != "" {
			why = w
		}
		reason, then := a.UnsupportedRefusal("name an agent the CLI already knows with `agent` instead (#509)")
		return &fleet.Error{
			Kind:    fleet.ErrorUnsupported,
			Reason:  reason,
			Message: "create: this driver cannot translate an agentSpec (" + why + "); " + then,
			Machine: d.machine,
		}
	}
	invalid := func(format string, args ...any) error {
		return &fleet.Error{Kind: fleet.ErrorInvalid, Message: "create: " + fmt.Sprintf(format, args...) + " (#509)", Machine: d.machine}
	}
	if spec.Agent != "" {
		return invalid("agent and agentSpec are mutually exclusive")
	}
	if err := a.Validate(); err != nil {
		return invalid("%s", err.Error())
	}
	// muster #631: this runtime translates none of the optional parts.
	if missing := terminalAgentSpecParts().Missing(*a); len(missing) > 0 {
		reason, then := a.UnsupportedRefusal("send the definition without it (#631)")
		return &fleet.Error{
			Kind:    fleet.ErrorUnsupported,
			Reason:  reason,
			Message: "create: this driver does not translate " + strings.Join(missing, ", ") + "; " + then,
			Machine: d.machine,
		}
	}
	return nil
}

// terminalAgentSpecParts is what this driver declares about the optional parts of
// a definition (muster #631): a declared "no" to each.
func terminalAgentSpecParts() *fleet.AgentSpecParts { return &fleet.AgentSpecParts{} }

// agentSpecPrep is what one create's definition becomes.
type agentSpecPrep struct {
	// dir is the plugin directory, readable by a confined session.
	dir string
	// args are the flags that load it, to go after the program name.
	args []string
	// drop removes the directory again, for a create that did not start.
	drop func()
}

// prepareAgentSpec renders the definition for one create: reads the knowledge
// index, writes the plugin directory called id, and returns the flags that load it.
// built.Agent is set to the plugin's own reference, so the default builder's
// `--agent` is the namespaced one; the create's pin (spec.Agent) stays the bare name.
func (d *Driver) prepareAgentSpec(spec fleet.SessionSpec, id string, built *fleet.SessionSpec) (*agentSpecPrep, error) {
	def := *spec.AgentSpec
	root, why := d.agentSpecRoot()
	if why != "" {
		reason, _ := def.UnsupportedRefusal("")
		return nil, &fleet.Error{Kind: fleet.ErrorUnsupported, Reason: reason, Message: "create: " + why, Machine: d.machine}
	}
	var index []byte
	if def.Knowledge != nil {
		text, err := agentdef.ReadIndex(def.Knowledge.Index)
		if err != nil {
			return nil, &fleet.Error{Kind: fleet.ErrorInvalid, Message: "create: " + err.Error() + " (#509)", Machine: d.machine}
		}
		index = text
	}
	dir, err := makeSessionDir(root, id)
	if err != nil {
		return nil, fmt.Errorf("create: rendering the agent definition: %w", err)
	}
	if err := writeAgentPlugin(dir, def, index); err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("create: rendering the agent definition: %w", err)
	}
	built.Agent = fleet.AgentId(agentSpecRef(def.Name))
	args := []string{"--plugin-dir", dir}
	if def.Knowledge != nil {
		args = append(args, "--add-dir", string(def.Knowledge.Home))
	}
	return &agentSpecPrep{dir: dir, args: args, drop: func() { _ = os.RemoveAll(dir) }}, nil
}

// writeAgentPlugin writes the plugin: a manifest naming the namespace, and one
// agent file holding the definition. Owner-only, like every file this driver keeps
// a session's text in.
func writeAgentPlugin(dir string, def fleet.AgentSpec, index []byte) error {
	manifest, err := json.Marshal(map[string]string{
		"name": agentSpecPlugin, "version": "0.0.0", "description": "agent definitions for one muster session",
	})
	if err != nil {
		return err
	}
	for _, f := range []struct {
		rel  string
		data []byte
	}{
		{filepath.Join(".claude-plugin", "plugin.json"), manifest},
		{filepath.Join("agents", def.Name+".md"), []byte(agentMarkdown(def, index))},
	} {
		p := filepath.Join(dir, f.rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(p, f.data, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// agentMarkdown renders a definition as the CLI's agent file: frontmatter naming it,
// then the body, which is the system prompt. The prompt comes first, then each
// instruction in the caller's order, then the note about the agent's memory with the
// index as it was read.
//
// The frontmatter values are written as JSON strings, which YAML reads as quoted
// scalars, so a colon, a quote or a leading symbol in a description cannot change
// what the field is. The model is not written here: the create's own `--model`
// carries it, validated where this driver validates models.
func agentMarkdown(def fleet.AgentSpec, index []byte) string {
	desc := def.Description
	if desc == "" {
		desc = "Agent " + def.Name
	}
	quoted, _ := json.Marshal(desc)
	var body []string
	if strings.TrimSpace(def.Prompt) != "" {
		body = append(body, strings.TrimRight(def.Prompt, "\n"))
	}
	for _, ins := range def.Instructions {
		body = append(body, strings.TrimRight(ins, "\n"))
	}
	if k := def.Knowledge; k != nil {
		body = append(body, strings.TrimRight(agentdef.Note(*k, index), "\n"))
	}
	if len(body) == 0 {
		body = append(body, "You are "+def.Name+".")
	}
	return "---\nname: " + def.Name + "\ndescription: " + string(quoted) + "\n---\n\n" + strings.Join(body, "\n\n") + "\n"
}

// insertAfterProgram puts args after argv's first element, the program: flags may
// come in any order, and this keeps them clear of anything a builder appended last.
func insertAfterProgram(argv, args []string) []string {
	if len(args) == 0 || len(argv) == 0 {
		return argv
	}
	out := make([]string, 0, len(argv)+len(args))
	out = append(out, argv[0])
	out = append(out, args...)
	return append(out, argv[1:]...)
}

// withKnowledgeGrant returns a sandbox request that also lets the session use the
// knowledge home, and read its own plugin directory. The service already adds the
// home to a create it lowers; this makes the driver right on its own, because a
// driver's Create is a public method. Never mutates the caller's request.
func withKnowledgeGrant(sb *fleet.SandboxSpec, def fleet.AgentSpec, pluginDir string) *fleet.SandboxSpec {
	out := *sb
	out.ReadPaths = slices.Clone(sb.ReadPaths)
	out.WritePaths = slices.Clone(sb.WritePaths)
	add := func(list *[]fleet.AbsolutePath, p fleet.AbsolutePath) {
		if !slices.Contains(*list, p) {
			*list = append(*list, p)
		}
	}
	add(&out.ReadPaths, fleet.AbsolutePath(pluginDir))
	if k := def.Knowledge; k != nil {
		switch {
		case slices.Contains(out.WritePaths, k.Home):
		case k.Write:
			add(&out.WritePaths, k.Home)
		default:
			add(&out.ReadPaths, k.Home)
		}
	}
	return &out
}
