package tmux

// # F-STOPTASKS: a `Stop` hook is told of the helpers that still run (#718)
//
// A session that asked another one something is told when that one is finished,
// and a turn that left a helper running is not: the helper's end starts another
// turn. The only word of a running helper is the list the runtime gives its `Stop`
// hook, so this asks for it: the candidate is run once in print mode, against a
// stand-in model that starts a background command and a sub-agent and ends the turn
// while both run. The first `Stop` lets them end. No account, no spend, and a home
// directory of its own.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/futurelastic/muster/internal/compat"
	"github.com/futurelastic/muster/internal/nextturn"
)

const (
	compatStopMark  = "CFSTOPTASKS-5d20e4"
	compatStopChild = "CFSTOPCHILD-91be7c"
	// The hook makes this file, and both helpers wait for it.
	compatStopRelease = "release"
	compatStopLog     = "stops.jsonl"
)

// compatStopTasks is the stand-in model, and what the candidate's `Stop` hook was
// given.
type compatStopTasks struct {
	mu       sync.Mutex
	home     string
	requests int // of the session itself, not of the sub-agent
	stops    []nextturn.HookInput
	output   string
}

func (r *compatStopTasks) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.NotFound(w, req)
		return
	}
	body, _ := io.ReadAll(io.LimitReader(req.Body, 16<<20))
	if strings.Contains(req.URL.Path, "count_tokens") {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"input_tokens":1}`)
		return
	}
	var ask struct {
		Model     string `json:"model"`
		Stream    bool   `json:"stream"`
		MaxTokens int    `json:"max_tokens"`
	}
	_ = json.Unmarshal(body, &ask)
	text := map[string]any{"type": "text", "text": "ok"}
	switch own := bytes.Contains(body, []byte(compatStopMark)); {
	case !own && bytes.Contains(body, []byte(compatStopChild)):
		for {
			if _, err := os.Stat(filepath.Join(r.home, compatStopRelease)); err == nil {
				break
			}
			select {
			case <-req.Context().Done():
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
	case own && ask.MaxTokens > 128: // not a title or another small request
		r.mu.Lock()
		r.requests++
		first := r.requests == 1
		r.mu.Unlock()
		if first {
			// The command gives up by itself: nothing is left behind by a run cut short.
			wait := `i=0; while [ ! -e ` + shQuote(filepath.Join(r.home, compatStopRelease)) + ` ] && [ $i -lt 900 ]; do sleep 0.1; i=$((i+1)); done`
			compatSay(w, ask.Model, ask.Stream,
				map[string]any{"type": "tool_use", "id": "toolu_1", "name": "Bash",
					"input": map[string]any{"command": wait, "description": "a helper", "run_in_background": true}},
				map[string]any{"type": "tool_use", "id": "toolu_2", "name": "Agent",
					"input": map[string]any{"description": "a helper", "prompt": compatStopChild, "subagent_type": "general-purpose", "run_in_background": true}})
			return
		}
	}
	compatSay(w, ask.Model, ask.Stream, text)
}

func (h *compatHarness) addStopTasks(s *compat.Suite) {
	const probe = "stop.tasks"
	s.Probes = append(s.Probes, compat.Probe{ID: probe, Stage: 1, Budget: 90 * time.Second, Run: h.probeStopTasks})
	s.Checks = append(s.Checks, compat.Check{ID: "F-STOPTASKS", Probes: []string{probe}, Eval: h.evalStopTasks})
}

func (h *compatHarness) probeStopTasks(ctx context.Context) error {
	seen := &h.ev.stopTasks
	home, err := os.MkdirTemp("", "cfc-stop-")
	if err != nil {
		return fmt.Errorf("scratch directory: %w", err)
	}
	defer os.RemoveAll(home)
	seen.home = home
	log := filepath.Join(home, compatStopLog)
	command := "{ cat; echo; } >> " + shQuote(log) + "; : > " + shQuote(filepath.Join(home, compatStopRelease))
	out, err := h.runPrint(ctx, seen, home, command, compatStopMark, "--allowedTools=Bash,Agent")
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(log)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("reading what the Stop hook was given: %w", err)
	}
	seen.mu.Lock()
	defer seen.mu.Unlock()
	seen.output = trimLine(out)
	for _, line := range bytes.Split(raw, []byte("\n")) {
		var in nextturn.HookInput
		if json.Unmarshal(line, &in) == nil {
			seen.stops = append(seen.stops, in)
		}
	}
	return nil
}

func (h *compatHarness) evalStopTasks() compat.Verdict {
	r := &h.ev.stopTasks
	r.mu.Lock()
	defer r.mu.Unlock()
	const helpers = 2
	switch {
	case r.requests == 0:
		return compat.Errored("the candidate made no model request to the stand-in endpoint (its first line of output: " + r.output + ")")
	case len(r.stops) == 0:
		return compat.Failed("no Stop hook ran when the turn ended: no session would ever be told that another one is finished")
	}
	first, known := r.stops[0].TasksRunning()
	last, _ := r.stops[len(r.stops)-1].TasksRunning()
	switch {
	case !known:
		return compat.Failed("a Stop hook is not told what still runs in the background: no session would ever be told that another one is finished")
	case first < helpers:
		return compat.Failed(fmt.Sprintf("a turn ended with a background command and a sub-agent running, and its Stop hook was told of %d of the %d: "+
			"a session would be told that another one is finished while it still works", first, helpers))
	case len(r.stops) == 1:
		return compat.Failed("no turn followed the end of the helpers, so no Stop hook was told that none runs: a session that used one would never read as finished")
	case last > 0:
		return compat.Failed(fmt.Sprintf("the helpers had ended and the last Stop hook was still told of %d: a session that used one would never read as finished", last))
	}
	return compat.Passed("a Stop hook was told of the background command and the sub-agent while they ran, and of none once they had ended")
}
