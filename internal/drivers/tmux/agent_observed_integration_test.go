//go:build !windows

package tmux

import (
	"context"
	"fmt"
	"os/exec"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #573, against a real multiplexer: twenty sessions created with
// `--agent x`, each started through the login-shell wrapper, so for its first
// moments the pane's root is a shell and not the runtime. The first listing at
// or after create + 5 s must carry `agent: x` for every one of them.
//
// Before the fix the answer came when the five-second process-table snapshot
// that was taken while the shell still held the pane expired — right at the
// bound, and with a runtime that takes longer than the listing cadence, later.
func TestEveryCreatedAgentIsListedWithinFiveSecondsOfCreate(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 stands in for the runtime (a binary that is not a shell and takes an --agent argument)")
	}
	r := newServerRig(t)
	d := New("testbox",
		WithBinary(r.wrapper), WithServer(r.name), WithLoginShell("/bin/sh"), WithProcessAgent(),
		WithCommandBuilder(func(fleet.SessionSpec, string) []string {
			return []string{"python3", "-c", "import time;time.sleep(600)", "--agent", "x"}
		}),
	)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	const n = 20
	created := map[string]time.Time{}
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("agent-%02d", i)
		if _, err := d.Create(ctx, testCaller, "k"+name, fleet.SessionSpec{
			Name: name, Cwd: fleet.AbsolutePath(t.TempDir()), Agent: "x",
		}); err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		created[name] = time.Now()
	}

	seen := map[string]time.Duration{}
	for len(seen) < n && ctx.Err() == nil {
		col, err := d.List(ctx, testCaller, driver.ListFilter{})
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range col.Items() {
			if _, done := seen[s.ID]; done || s.Agent != "x" {
				continue
			}
			seen[s.ID] = time.Since(created[s.ID])
		}
		time.Sleep(100 * time.Millisecond)
	}
	for name, at := range created {
		got, ok := seen[name]
		if !ok {
			t.Errorf("%s: never listed with agent x (created %v ago)", name, time.Since(at).Round(time.Second))
			continue
		}
		if got > 5*time.Second {
			t.Errorf("%s: listed with agent x only %v after create, want within 5 s", name, got.Round(time.Millisecond))
		}
	}
}
