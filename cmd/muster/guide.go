package main

import (
	"embed"
	"fmt"
	"io"
	"strings"
)

// The guide (muster #745): how to set the service up, repair it and call it,
// from the installed binary alone. The text is embedded, so it describes this
// build and needs no network and no checkout. A setting cannot add to it.
//
// The text names no file that exists only in the source repository, and holds no
// secret, address or person; guide_test.go holds it to that, and to naming only
// commands, flags, routes and doctor rows this build has.

//go:embed guide/*.md
var guideFS embed.FS

type guideTopic struct{ name, summary string }

var guideTopics = []guideTopic{
	{"setup", "from nothing to a running service, its clients and runtimes"},
	{"repair", "what to do when something fails, one entry per doctor row"},
	{"api", "the first call, sending input and reading the outcome"},
}

// guideText is a topic's Markdown.
func guideText(name string) (string, bool) {
	raw, err := guideFS.ReadFile("guide/" + name + ".md")
	if err != nil {
		return "", false
	}
	// A checkout on Windows may carry CRLF.
	return strings.ReplaceAll(string(raw), "\r\n", "\n"), true
}

// repairEntry is the heading of the repair entry that covers a doctor row. Rows
// named after a peer, a runtime or a key list share one entry per kind.
func repairEntry(id string) string {
	switch {
	case strings.HasPrefix(id, "peer.") && id != "peer.self-credential":
		// A machine id may hold dots, so only the last part names the kind.
		return "peer.<machine>." + id[strings.LastIndex(id, ".")+1:]
	case strings.HasPrefix(id, "runtime.acp."):
		if strings.HasSuffix(id, ".guard") {
			return "runtime.acp.<id>.guard"
		}
		return "runtime.acp.<id>"
	case strings.HasPrefix(id, "humanProof.") && id != "humanProof.people":
		return "humanProof.<n>"
	}
	return id
}

// runGuide handles `muster guide [<topic>]`.
func runGuide(args []string, stdout, stderr io.Writer) (handled bool, code int) {
	if len(args) == 0 || args[0] != "guide" {
		return false, 0
	}
	p, done, err := parseVerb("guide", args[1:], stdout)
	if done {
		return true, 0
	}
	if err == nil && len(p.pos) > 1 {
		err = badUsage("guide", "one topic at a time")
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return true, 2
	}

	var out any
	var text string
	if len(p.pos) == 0 {
		type topic struct {
			Name    string `json:"name"`
			Summary string `json:"summary"`
		}
		var list []topic
		lines := []string{"Topics:"}
		for _, t := range guideTopics {
			list = append(list, topic{t.name, t.summary})
			lines = append(lines, fmt.Sprintf("  muster guide %-8s %s", t.name, t.summary))
		}
		out, text = map[string]any{"topics": list}, strings.Join(lines, "\n")+"\n"
	} else {
		name := p.pos[0]
		md, ok := guideText(name)
		if !ok {
			var names []string
			for _, t := range guideTopics {
				names = append(names, t.name)
			}
			if near := nearest(name, names); near != "" {
				fmt.Fprintf(stderr, "muster guide: no topic %q; did you mean %q? Run: muster guide %s\n", name, near, near)
			} else {
				fmt.Fprintf(stderr, "muster guide: no topic %q. Run: muster guide\n", name)
			}
			return true, 2
		}
		summary := ""
		for _, t := range guideTopics {
			if t.name == name {
				summary = t.summary
			}
		}
		out, text = map[string]string{"name": name, "summary": summary, "markdown": md}, md
	}

	if p.JSON {
		err = writeJSON(stdout, out)
	} else {
		_, err = io.WriteString(stdout, text)
	}
	if err != nil {
		fmt.Fprintln(stderr, "muster guide:", err)
		return true, 1
	}
	return true, 0
}
