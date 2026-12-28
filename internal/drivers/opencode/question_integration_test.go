//go:build unix

package opencode

// muster #812 against the REAL runtime (opt-in, FLEET_OPENCODE_INTEGRATION=1,
// on each line it was given a binary for; see integrationRuntimes). The model is
// a stub on the loopback that calls the runtime's own question tool.

import (
	"context"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

const twoQuestionCall = `TOOL:question {"questions":[{"question":"Pick one","header":"H1","options":[{"label":"A","description":"a"},{"label":"B","description":"b"}]},{"question":"Pick many","header":"H2","multiple":true,"options":[{"label":"X","description":"x"},{"label":"Y","description":"y"}]}]}`

func TestIntegration_AQuestionIsReadAnsweredAndDismissed(t *testing.T) {
	v1, v2 := integrationRuntimes(t)
	for _, line := range []struct{ name, bin string }{{"1.x", v1}, {"2.x", v2}} {
		t.Run(line.name, func(t *testing.T) {
			if line.bin == "" {
				t.Skip("no binary for this line")
			}
			stub, rec := v2RecordingStub(t)
			d, _ := integrationDriver(t, line.bin, WithDeadline(90_000))
			ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
			defer cancel()
			create := func(key string) (fleet.SessionRef, driver.EventStream) {
				stream := subscribe(t, d, driver.SubscribeFilter{})
				sess, err := d.Create(ctx, testReq, key, fleet.SessionSpec{
					Cwd: fleet.AbsolutePath(t.TempDir()), Model: "stub/m", Env: v2StubEnv(t, stub, false),
					Prompt: twoQuestionCall,
				})
				if err != nil {
					t.Fatalf("Create: %v", err)
				}
				t.Cleanup(func() { _, _ = d.Close(context.Background(), testReq, sess.SessionRef) })
				return sess.SessionRef, stream
			}
			waiting := func(stream driver.EventStream, question string) *fleet.SessionPrompt {
				p := wire2StateFor(t, stream, 60*time.Second, func(s fleet.SessionState) bool {
					return s.Status == fleet.StatusWaitingInput && s.Prompt != nil && s.Prompt.Question == question
				})
				return p.State.Prompt
			}
			idle := func(stream driver.EventStream) {
				wire2StateFor(t, stream, 60*time.Second, func(s fleet.SessionState) bool { return s.Status == fleet.StatusIdle })
			}
			answer := func(ref fleet.SessionRef, resp fleet.Response) {
				rc, err := d.Respond(ctx, testReq, ref, resp)
				if err != nil || rc.Outcome != fleet.OutcomeSubmitted {
					t.Fatalf("Respond(%+v) = %s (%s), %v", resp, rc.Outcome, rc.Reason, err)
				}
			}

			ref, stream := create("k-answer")
			first := waiting(stream, "Pick one")
			st, err := d.State(ctx, testReq, ref)
			if err != nil || st.Status != fleet.StatusWaitingInput || st.Prompt == nil || st.Prompt.Nonce != first.Nonce {
				t.Fatalf("State = %+v, %v; want the question the stream showed", st, err)
			}
			words := "my own words 812"
			answer(ref, fleet.Response{Text: &words, Nonce: first.Nonce})
			second := waiting(stream, "Pick many")
			more := "extra words 812"
			answer(ref, fleet.Response{Choices: []int{1}, Text: &more, Nonce: second.Nonce})
			waitForRequest(t, rec, `\"Pick one\"=\"my own words 812\", \"Pick many\"=\"X, extra words 812\"`)
			idle(stream)

			ref, stream = create("k-dismiss")
			first = waiting(stream, "Pick one")
			answer(ref, fleet.Response{Cancel: true, Nonce: first.Nonce})
			idle(stream)
			if st, err = d.State(ctx, testReq, ref); err != nil || st.Status != fleet.StatusIdle {
				t.Fatalf("State after a dismissal = %+v, %v; want idle", st, err)
			}
		})
	}
}
