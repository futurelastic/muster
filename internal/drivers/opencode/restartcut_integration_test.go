//go:build unix

package opencode

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #840 against the REAL runtime (opt-in, FLEET_OPENCODE_INTEGRATION=1): a
// turn waiting on a 1.x runtime's tool servers, cut by a clean stop with adoption
// on, reads interrupted after the restart and after the next one; a turn the caller
// aborted still reads failed. muster #992 is the same when the service ends without
// a clean stop, where the question is cut under a runtime that is still running.
// One tool server accepts the connection and never
// answers, which is what keeps the runtime's GET /mcp open. No model is reached,
// so nothing is spent.
func TestIntegration_ATurnCutByARestartWhileStillAskedReadsInterrupted(t *testing.T) {
	requireOpencodeIntegration(t)
	if !adoptSupported {
		t.Skip("adoption is not supported on this platform")
	}
	stop := make(chan struct{})
	silent := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-stop:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(silent.Close)
	t.Cleanup(func() { close(stop) }) // cleanups run last first

	cases := []struct {
		name string
		// wait is how long after the send the turn is left before anything happens.
		wait  time.Duration
		abort bool
		// unclean ends the first service as a crash does: the runtime is left
		// running and its open question is cut.
		unclean   bool
		outcome   string
		retryable bool
	}{
		{name: "the restart cuts it", wait: 3 * time.Second, outcome: "interrupted", retryable: true},
		{name: "the restart cuts it at once", outcome: "interrupted", retryable: true},
		{name: "the caller aborts it first", wait: 3 * time.Second, abort: true, outcome: "failed"},
		{name: "the service dies under it", wait: 3 * time.Second, unclean: true, outcome: "interrupted", retryable: true},
		{name: "the caller aborts it, then the service dies", wait: 3 * time.Second, abort: true, unclean: true, outcome: "failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cwd := t.TempDir()
			config := `{"$schema":"https://opencode.ai/config.json","provider":{"standin":{"npm":"@ai-sdk/openai-compatible",` +
				`"options":{"baseURL":"http://127.0.0.1:1/v1","apiKey":"not-a-real-key"},"models":{"m":{"name":"M"}}}}}`
			if err := os.WriteFile(filepath.Join(cwd, "opencode.json"), []byte(config), 0o644); err != nil {
				t.Fatal(err)
			}
			_, creds := credentialStoreForTest(t)
			state, root := t.TempDir(), t.TempDir()
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel()
			req := fleet.RequestFrom(fleet.Caller{Principal: "integration-test"})
			start := func() *Driver {
				d, err := New(ctx, "test-machine", WithSessionRoot(root), WithStateDir(state), WithAdoption(true),
					WithSessionCredentials(creds), WithMessagingTool(silent.URL), shortMessagingWait())
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				return d
			}
			d := start()
			stopEnginesUnder(t, root)
			sess, err := d.Create(ctx, req, "k1", fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd), Model: "standin/m"})
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			if _, err := d.Send(ctx, req, sess.SessionRef, "hello", driver.SendOptions{Submit: true}); err != nil {
				t.Fatalf("Send: %v", err)
			}
			time.Sleep(tc.wait)
			if tc.abort {
				if _, err := d.Interrupt(ctx, req, sess.SessionRef); err != nil {
					t.Fatalf("Interrupt: %v", err)
				}
				time.Sleep(2 * time.Second)
			}
			for i, when := range []string{"after the restart", "after a second restart"} {
				if tc.unclean && i == 0 {
					known, ok := d.wasSeen(sess.ID)
					if !ok {
						t.Fatal("the session is not held")
					}
					leakGuard(t, known.srv.proc.pid())
					known.srv.detach()
				}
				if err := d.Shutdown(); err != nil {
					t.Fatal(err)
				}
				time.Sleep(4 * time.Second) // longer than the runtime takes to record a cut question
				d = start()
				st, err := d.State(ctx, req, sess.SessionRef)
				if err != nil {
					t.Fatalf("%s: State: %v", when, err)
				}
				t.Logf("%s: status %s, lastTurn %+v", when, st.Status, st.LastTurn)
				if turn := st.LastTurn; turn == nil || turn.Outcome != tc.outcome || turn.Retryable != tc.retryable {
					t.Errorf("%s: lastTurn = %+v, want %s, retryable %v", when, turn, tc.outcome, tc.retryable)
				}
			}
			_, _ = d.Close(ctx, req, sess.SessionRef)
			_ = d.Shutdown()
		})
	}
}
