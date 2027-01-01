package codex

import (
	"slices"
	"strings"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/agentdef"
)

// A portable agent definition on a create (muster #910, #509). It becomes developer
// instructions of the thread, in front of the text of a contextRef, because Codex has no
// agent of its own that a thread could be started as. Nothing of it is a file Codex reads
// or a setting, so nothing in it is expanded and it changes no part of the start gate.
//
// The text is kept with the session (contextName) and sent again as it was with every
// start. It is not made anew, also not the knowledge index: the server keeps the text of
// the first start in the conversation, so another one would not reach the model until the
// conversation is compacted, and one that is not sent would be gone from then on (measured).

// definitionOnly is the record's contextRef of a session that was created with a definition
// and no contextRef. It is no path. A build that knows no definitions finds the kept text
// by it, and does not start the session again without one.
const definitionOnly = "agentSpec"

// instructionsOnly is the record's contextRef of a session created with the operator's
// instruction files (muster #1037) and neither a definition nor a contextRef. Like
// definitionOnly it is no path: the kept developer text is found by it, so the rules are
// sent again as they were on every start.
const instructionsOnly = "instructions"

// definitionParts is which optional parts of a definition this driver translates: commands,
// and a named tool server, which is one the operator configured in `codex.mcp` (#631, #1038).
// A plugin is not translated here.
func definitionParts() *fleet.AgentSpecParts {
	return &fleet.AgentSpecParts{Commands: true, McpServers: true}
}

// checkDefinition refuses a definition this runtime must not or cannot follow. The service
// refuses most of it first; a driver's Create is a public method.
func (d *Driver) checkDefinition(spec fleet.SessionSpec) error {
	a := spec.AgentSpec
	if a == nil {
		return nil
	}
	if spec.Agent != "" {
		return d.refuse(fleet.ErrorInvalid, "agent and agentSpec are mutually exclusive")
	}
	if err := a.Validate(); err != nil {
		return d.refuse(fleet.ErrorInvalid, "%s", err.Error())
	}
	if missing := definitionParts().Missing(*a); len(missing) > 0 {
		reason, then := a.UnsupportedRefusal("send the definition without it")
		return &fleet.Error{Kind: fleet.ErrorUnsupported, Reason: reason, Machine: d.machine,
			Message: "create: the codex runtime does not translate " + strings.Join(missing, ", ") + "; " + then}
	}
	return d.checkDefinitionAccess(a, spec.Sandbox)
}

// checkDefinitionAccess is the part of checkDefinition that judges the
// definition's access against the create's sandbox, before anything of the
// session exists.
func (d *Driver) checkDefinitionAccess(a *fleet.AgentSpec, sb *fleet.SandboxSpec) error {
	switch {
	case a.Access == fleet.AgentAccessAllow:
		// Also where the machine's policy adds a sandbox: that would be another access than
		// the one asked for.
		return d.refuse(fleet.ErrorUnsupported, "agentSpec.access `allow`, sent or set by this machine's createPolicy, asks for a session with no sandbox, "+
			"and the codex runtime starts none; `sandboxed` acts without asking inside the sandbox")
	case a.Access == fleet.AgentAccessAsk && sb == nil:
		return d.refuse(fleet.ErrorUnsupported, "a session of the codex runtime runs only inside this service's sandbox, and agentSpec.access `ask` brings none: "+
			"send the definition without `access` and with `sandbox` (an empty object is enough)")
	}
	return nil
}

// withHome is the sandbox of a create with the definition's knowledge home in it. The
// service has put it there already; this makes the driver right on its own.
func withHome(sb fleet.SandboxSpec, a *fleet.AgentSpec) *fleet.SandboxSpec {
	if a == nil || a.Knowledge == nil {
		return &sb
	}
	home := a.Knowledge.Home
	switch {
	case slices.Contains(sb.WritePaths, home):
	case a.Knowledge.Write:
		sb.WritePaths = append(slices.Clone(sb.WritePaths), home)
	case !slices.Contains(sb.ReadPaths, home):
		sb.ReadPaths = append(slices.Clone(sb.ReadPaths), home)
	}
	return &sb
}

// developerText is what the thread of a create gets as developer instructions: the
// operator's own rules (operatorinstructions.go, muster #1037), then the definition, and
// then the text of its contextRef. It is one message, so the parts' limits are stated
// together (keptMaxBytes) and checked here.
func (d *Driver) developerText(spec fleet.SessionSpec, g grants) (string, error) {
	rules, err := d.operatorInstructionsFor()
	if err != nil {
		return "", err
	}
	context, err := d.readText("contextRef", spec.ContextRef, contextMaxBytes, nil)
	if err != nil {
		return "", err
	}
	var parts []string
	if strings.TrimSpace(rules) != "" {
		parts = append(parts, rules)
	}
	if a := spec.AgentSpec; a != nil {
		about := "You are the agent `" + a.Name + "`."
		if a.Description != "" {
			about += " " + a.Description
		}
		parts = append(parts, about, a.Prompt)
		parts = append(parts, a.Instructions...)
		if len(a.Commands) > 0 {
			parts = append(parts, agentdef.CommandsNote(a.Commands))
		}
		if k := a.Knowledge; k != nil {
			// A session that may write in its home can put a link in the index's place,
			// and this service is not confined: so it reads only what the session itself
			// may read.
			index, err := d.readText("agentSpec.knowledge.index", k.Index, fleet.AgentKnowledgeMaxIndexBytes, slices.Concat(g.read, g.write))
			if err != nil {
				return "", err
			}
			parts = append(parts, agentdef.Note(*k, []byte(index)))
		}
	}
	parts = append(parts, context)
	var out []string
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			out = append(out, strings.TrimRight(p, "\n"))
		}
	}
	text := strings.Join(out, "\n\n")
	if len(text) > keptMaxBytes {
		return "", d.refuse(fleet.ErrorInvalid, "the developer instructions (the operator's instruction files, the definition and its memory index, and the contextRef together) are %d bytes; the limit is %d", len(text), keptMaxBytes)
	}
	return text, nil
}
