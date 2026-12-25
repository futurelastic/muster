//go:build unix

package opencode

// muster #749 against a real runtime (FLEET_OPENCODE_INTEGRATION=1): a waiting
// message starts no turn in an idle session, is in the request of the turn an
// ordinary prompt starts, and joins a turn that is running.

import (
	"context"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

func TestIntegration_AWaitingMessageJoinsATurnAndStartsNone(t *testing.T) {
	v1, v2 := integrationRuntimes(t)
	for _, line := range []struct{ name, bin string }{{"1.x", v1}, {"2.x", v2}} {
		t.Run(line.name, func(t *testing.T) {
			if line.bin == "" {
				t.Skip("no binary for this line")
			}
			stub, rec := v2RecordingStub(t)
			d, _ := integrationDriver(t, line.bin, WithDeadline(90_000), WithStateDir(t.TempDir()))
			ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
			defer cancel()
			sess, err := d.Create(ctx, testReq, "k-waiting", fleet.SessionSpec{
				Cwd: fleet.AbsolutePath(t.TempDir()), Model: "stub/m", Env: v2StubEnv(t, stub, true),
				Prompt: "OPENING-TURN",
			})
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			ref := fleet.SessionRef{ID: sess.ID}
			defer func() { _, _ = d.Close(ctx, testReq, sess.SessionRef) }()

			idle := func() {
				t.Helper()
				waitForRequest(t, rec, "OPENING-TURN")
				// Quiet for two seconds: no request and not busy.
				last, since := -1, time.Now()
				for time.Since(since) < 2*time.Second {
					k, _ := d.wasSeen(ref.ID)
					busy := d.seenBusy(ctx, k.srv, ref.ID)
					if n := stub.requests(); n != last || busy {
						last, since = n, time.Now()
					}
					if ctx.Err() != nil {
						t.Fatal("the session never went quiet")
					}
					time.Sleep(200 * time.Millisecond)
				}
			}
			stage := func(id string, seq int64, text string) {
				t.Helper()
				if _, refusal, err := d.NextTurnCheck(ctx, ref); err != nil || refusal != "" {
					t.Fatalf("check: %q %v", refusal, err)
				}
				err := d.StageNextTurn(ctx, ref, driver.NextTurnMessage{ID: id, Seq: seq, Text: text,
					ExpiresAt: time.Now().Add(time.Hour)})
				if err != nil {
					t.Fatal(err)
				}
			}
			queued := func(id string) bool {
				results, err := d.NextTurnPoll(ctx, ref, "")
				if err != nil {
					t.Fatal(err)
				}
				for _, r := range results {
					if r.ID == id {
						return r.Outcome == fleet.OutcomeQueued
					}
				}
				return false
			}
			send := func(text string) {
				t.Helper()
				r, err := d.Send(ctx, fleet.RequestFrom(ledgerCaller), ref, text, driver.SendOptions{Submit: true})
				if err != nil {
					t.Fatalf("send %q: %+v %v", text, r, err)
				}
			}

			idle()
			before := stub.requests()
			stage("one", 1, "WAITING-ONE")
			time.Sleep(5 * time.Second)
			if n := stub.requests(); n != before {
				t.Fatalf("a waiting message started a turn: %d model requests, then %d", before, n)
			}

			send("ORDINARY-TURN")
			body := waitForRequest(t, rec, "ORDINARY-TURN")
			if !strings.Contains(body, "WAITING-ONE") {
				t.Errorf("the turn's request lacks the waiting message:\n%s", truncate([]byte(body), 4000))
			}
			waitFor(t, "the outcome of the first", func() bool { return queued("one") })

			idle()
			send("TOOL:bash sleep 6")
			waitForRequest(t, rec, "TOOL:bash sleep 6")
			time.Sleep(time.Second)
			stage("two", 2, "WAITING-TWO")
			waitForRequest(t, rec, "WAITING-TWO")
			waitFor(t, "the outcome of the second", func() bool { return queued("two") })
		})
	}
}
