package tmux

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/futurelastic/muster/internal/compat"
)

// # M-SEND-RO: a send delivers while a read-only client is attached (#543)
//
// The other checks judge the agent runtime. This one judges the multiplexer: on
// 3.7c a bare `send-keys` borrows the most recently active attached client as
// its target and is refused with "client is read-only" while one of the
// service's own control clients is attached — every send to every session, on
// a machine where the service is running. A candidate cannot cause or fix that,
// so the probe needs no session of its own beyond a pane that reads input: it
// attaches a client the way the service does, sends through the driver's own
// path, and looks at the pane.

// compatMuxSend is what the probe saw.
type compatMuxSend struct {
	ran       bool
	version   string // the multiplexer's own -V line
	attached  string // how the read-only client was attached: "-f read-only" or "-r"
	sendErr   error
	delivered bool
}

const (
	compatMuxToken  = "cfc-ro-send-"
	compatMuxAttach = 5 * time.Second
	compatMuxLand   = 5 * time.Second
)

func (h *compatHarness) addMuxSend(s *compat.Suite) {
	s.Probes = append(s.Probes, compat.Probe{
		ID: "mux.send", Stage: 1, Needs: []string{"world.up"}, Budget: 45 * time.Second,
		Run: h.muxSendProbe,
	})
}

func (h *compatHarness) muxSendProbe(ctx context.Context) error {
	w := h.world
	ev := &h.ev.muxSend
	ev.version = w.tmuxVersion

	name := w.label + "-mux-send"
	if out, err := w.tmux(ctx, "new-session", "-d", "-s", name, "-x", "80", "-y", "24", "--", "sh", "-c", "exec cat"); err != nil {
		return fmt.Errorf("starting a session that reads input: %v: %s", err, strings.TrimSpace(out))
	}
	defer func() { _, _ = w.tmux(context.WithoutCancel(ctx), "kill-session", "-t", exactSession(name)) }()
	out, err := w.tmux(ctx, "list-panes", "-t", name, "-F", "#{pane_id}")
	pane := strings.TrimSpace(out)
	if err != nil || pane == "" {
		return fmt.Errorf("finding the pane of the session that reads input: %v: %s", err, pane)
	}

	// The same client the service attaches, then the older form for a
	// multiplexer that does not know -f.
	for _, form := range []struct {
		label string
		args  []string
	}{
		{"-f read-only", append(cmdAttachArgs(false), "-t", name)},
		{"-r", append(cmdAttachArgs(true), "-t", name)},
	} {
		stop, ok := h.attachReadOnly(ctx, form.args)
		if ok {
			defer stop()
			ev.attached = form.label
			break
		}
		stop()
	}
	if ev.attached == "" {
		return fmt.Errorf("could not attach a read-only client to the private server (-V reads %q), so the send could not be tried with one attached", w.tmuxVersion)
	}

	ev.ran = true
	token := compatMuxToken + w.nonce
	for _, args := range [][]string{
		{"send-keys", "-t", pane, "-l", token},
		{"send-keys", "-t", pane, "C-m"},
	} {
		if _, err := w.d.run(ctx, w.d.bin, args...); err != nil {
			ev.sendErr = err
			return nil // evidence: the check reads it
		}
	}
	deadline := time.Now().Add(compatMuxLand)
	for time.Now().Before(deadline) && ctx.Err() == nil {
		if sc, ok := w.d.captureForClassify(ctx, pane); ok && strings.Contains(strings.Join(sc.lines, "\n"), token) {
			ev.delivered = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	return nil
}

// attachReadOnly starts one control client with args and waits until the
// server lists a read-only client. stop detaches it; it is always safe to call.
func (h *compatHarness) attachReadOnly(ctx context.Context, args []string) (stop func(), ok bool) {
	w := h.world
	cmd := exec.CommandContext(ctx, w.mux, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return func() {}, false
	}
	if err := cmd.Start(); err != nil {
		return func() {}, false
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	stop = func() {
		_ = stdin.Close()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	}
	deadline := time.Now().Add(compatMuxAttach)
	for time.Now().Before(deadline) && ctx.Err() == nil {
		select {
		case <-done:
			return stop, false
		default:
		}
		if out, err := w.tmux(ctx, "list-clients", "-F", "#{client_readonly}"); err == nil && strings.Contains(out, "1") {
			return stop, true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return stop, false
}

func (h *compatHarness) addMuxSendChecks(s *compat.Suite) {
	s.Checks = append(s.Checks, compat.Check{ID: "M-SEND-RO", Probes: []string{"mux.send"}, Eval: func() compat.Verdict {
		r := h.ev.muxSend
		version := r.version
		if version == "" {
			version = "an unknown version"
		}
		switch {
		case !r.ran:
			return compat.Errored("the probe did not get as far as sending")
		case r.sendErr != nil:
			return compat.Failed(fmt.Sprintf("a send into a session was refused while a read-only client was attached (%s; %s): %v", version, r.attached, r.sendErr))
		case !r.delivered:
			return compat.Failed(fmt.Sprintf("a send was accepted while a read-only client was attached (%s; %s), but the keys never reached the pane", version, r.attached))
		}
		return compat.Passed(fmt.Sprintf("a send delivers into a session while a read-only client is attached (%s; client attached with %s)", version, r.attached))
	}})
}
