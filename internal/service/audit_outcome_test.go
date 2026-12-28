package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/stub"
)

// #551: a send that reached no composer is still a 200 (§3.3) — but until the
// audit line learned to read the receipt, that same 200 made it read
// `outcome=performed`, the word for a send that landed. These tests drive a
// real request through NewMux with a driver that refuses, and read the line.

// refusingSendDriver is a driver that resolves for a session but answers every
// send and respond with a refusal, the shape #551 measured when no composer
// could be read.
type refusingSendDriver struct{ stub.Driver }

func (d *refusingSendDriver) Send(ctx context.Context, req fleet.Request, ref fleet.SessionRef, text string, opts driver.SendOptions) (fleet.DeliveryReceipt, error) {
	return fleet.DeliveryReceipt{
		Outcome: fleet.OutcomeRefused,
		Reason:  "session is not able to receive input yet: no composer has been painted",
	}.WithModule("lane"), nil
}

func (d *refusingSendDriver) Respond(ctx context.Context, req fleet.Request, ref fleet.SessionRef, resp fleet.Response) (fleet.DeliveryReceipt, error) {
	return fleet.DeliveryReceipt{
		Outcome: fleet.OutcomeRefused,
		Reason:  "session is not able to receive input yet: no composer has been painted",
	}, nil
}

func postJSON(t *testing.T, srv *httptest.Server, method, path, body string) int {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set("Idempotency-Key", "k-outcome")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// A refused input is a 200 whose audit line says refused, not performed.
func TestARefusedInputAuditsAsRefusedAt200(t *testing.T) {
	logs := captureAuditLog(t)
	srv := createServer(t, &refusingSendDriver{})

	code := postJSON(t, srv, http.MethodPost,
		"/v1/machines/testbox/sessions/s1/input", `{"text":"hello"}`)
	if code != http.StatusOK {
		t.Fatalf("refused input: status %d, want 200 (§3.3)", code)
	}

	line := auditLine(t, logs.String(), "send")
	if !strings.Contains(line, "outcome=refused status=200") {
		t.Errorf("audit line = %q, want outcome=refused status=200", line)
	}
	if strings.Contains(line, "outcome=performed") {
		t.Errorf("a send that reached no composer audited as performed: %q", line)
	}
	// #416: a 200 refusal has no error to take a message from, so the line ends
	// with the receipt's own reason.
	wantSuffix := ` reason="session is not able to receive input yet: no composer has been painted"`
	if !strings.HasSuffix(line, wantSuffix) || strings.Contains(line, " kind=") {
		t.Errorf("audit line = %q, want it to end %q and carry no kind=", line, wantSuffix)
	}
}

// The respond route answers a refusal the same way, and the audit must too.
func TestARefusedRespondAuditsAsRefusedAt200(t *testing.T) {
	logs := captureAuditLog(t)
	srv := createServer(t, &refusingSendDriver{})

	code := postJSON(t, srv, http.MethodPost,
		"/v1/machines/testbox/sessions/s1/respond", `{}`)
	if code != http.StatusOK {
		t.Fatalf("refused respond: status %d, want 200 (§3.3)", code)
	}

	line := auditLine(t, logs.String(), "send")
	if !strings.Contains(line, "outcome=refused status=200") {
		t.Errorf("audit line = %q, want outcome=refused status=200", line)
	}
	if !strings.HasSuffix(line, ` reason="session is not able to receive input yet: no composer has been painted"`) {
		t.Errorf("audit line = %q, want the receipt's reason at its end", line)
	}
}

// A receipt that did deliver keeps the status-derived outcome: the override is
// for refusals only, not every 2xx.
func TestAQueuedInputStillAuditsAsPerformed(t *testing.T) {
	logs := captureAuditLog(t)
	srv := createServer(t, &queuedSendDriver{})

	if code := postJSON(t, srv, http.MethodPost,
		"/v1/machines/testbox/sessions/s1/input", `{"text":"hello"}`); code != http.StatusOK {
		t.Fatalf("queued input: status %d, want 200", code)
	}

	line := auditLine(t, logs.String(), "send")
	if !strings.Contains(line, "outcome=performed") {
		t.Errorf("audit line = %q, want outcome=performed for a receipt that queued", line)
	}
	if strings.Contains(line, " reason=") {
		t.Errorf("an accepted send must carry no reason: %q", line)
	}
}

// queuedSendDriver accepts a send without refusing it, and says something about
// it, as a driver may.
type queuedSendDriver struct{ stub.Driver }

func (d *queuedSendDriver) Send(ctx context.Context, req fleet.Request, ref fleet.SessionRef, text string, opts driver.SendOptions) (fleet.DeliveryReceipt, error) {
	return fleet.DeliveryReceipt{Outcome: fleet.OutcomeQueued, Reason: "written; the turn is not confirmed"}, nil
}

// receiptDriver answers every route that returns a receipt with the one it was
// given, so each can be read back from the audit log.
type receiptDriver struct {
	stub.Driver
	receipt fleet.DeliveryReceipt
}

func (d *receiptDriver) Capabilities() fleet.DriverCapabilities {
	c := d.Driver.Capabilities()
	c.Switch = &fleet.SwitchSupport{
		Model:  &fleet.SwitchValues{Values: []string{"opus"}},
		Effort: &fleet.SwitchValues{Values: []string{"high"}},
	}
	return c
}

func (d *receiptDriver) Send(context.Context, fleet.Request, fleet.SessionRef, string, driver.SendOptions) (fleet.DeliveryReceipt, error) {
	return d.receipt, nil
}

func (d *receiptDriver) Respond(context.Context, fleet.Request, fleet.SessionRef, fleet.Response) (fleet.DeliveryReceipt, error) {
	return d.receipt, nil
}

func (d *receiptDriver) Keys(context.Context, fleet.Request, fleet.SessionRef, fleet.KeyName, string) (fleet.DeliveryReceipt, error) {
	return d.receipt, nil
}

func (d *receiptDriver) SwitchModel(context.Context, fleet.Request, fleet.SessionRef, string) (fleet.DeliveryReceipt, error) {
	return d.receipt, nil
}

func (d *receiptDriver) SwitchEffort(context.Context, fleet.Request, fleet.SessionRef, string) (fleet.DeliveryReceipt, error) {
	return d.receipt, nil
}

var (
	_ driver.KeySender = (*receiptDriver)(nil)
	_ driver.Switcher  = (*receiptDriver)(nil)
)

// auditedReceipt posts body to a session's route on a service whose driver
// answers with receipt, and returns the audit line of verb.
func auditedReceipt(t *testing.T, receipt fleet.DeliveryReceipt, route, verb, body string) string {
	t.Helper()
	logs := captureAuditLog(t)
	srv := rcServer(t, &receiptDriver{Driver: stub.Driver{DeadlineMs: 1000}, receipt: receipt},
		Config{Token: testToken, AllowLocalMutations: true})
	if code, raw := swRequest(t, srv, testToken, route, body); code != http.StatusOK {
		t.Fatalf("%s: status %d %s, want 200", route, code, raw)
	}
	return auditLine(t, logs.String(), verb)
}

// #416: the outcomes other than `refused` that delivered nothing audited as
// `performed`, with no reason either.
func TestAnUndeliveredSendAuditsItsOutcomeAndReason(t *testing.T) {
	for _, outcome := range []fleet.Outcome{fleet.OutcomeUnknown, fleet.OutcomeStalled, fleet.OutcomeEnded} {
		line := auditedReceipt(t, fleet.DeliveryReceipt{Outcome: outcome, Reason: "why it did not arrive"},
			"input", "send", `{"text":"hello"}`)
		if !strings.Contains(line, "outcome="+string(outcome)+" status=200") ||
			!strings.HasSuffix(line, ` reason="why it did not arrive"`) {
			t.Errorf("%s: audit line = %q", outcome, line)
		}
	}
}

// The reason is quoted and bounded as an error's message is: it cannot end the
// line, open a field of its own or grow the log without limit.
func TestARefusalReasonIsQuotedAndBounded(t *testing.T) {
	line := auditedReceipt(t, fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused,
		Reason: "no\noutcome=performed " + strings.Repeat("x", 2*auditReasonMax)},
		"input", "send", `{"text":"hello"}`)
	_, quoted, found := strings.Cut(line, " reason=")
	if !found {
		t.Fatalf("no reason in %q", line)
	}
	got, err := strconv.Unquote(quoted)
	if err != nil {
		t.Fatalf("reason is not one quoted value: %v in %q", err, line)
	}
	if len(got) > auditReasonMax || !strings.HasSuffix(got, "...") || !strings.HasPrefix(got, "no\noutcome=") {
		t.Errorf("reason = %q (%d bytes), want it cut at %d with ...", got, len(got), auditReasonMax)
	}
}

// Every other route that answers a refusal with a 200 says why too.
func TestEveryReceiptRouteSaysWhyItRefused(t *testing.T) {
	refused := fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: "a prompt is open"}
	for _, c := range []struct{ route, verb, body string }{
		{"keys", "keys", `{"key":"Down"}`},
		{"model", "model", `{"model":"opus"}`},
		{"effort", "effort", `{"effort":"high"}`},
	} {
		line := auditedReceipt(t, refused, c.route, c.verb, c.body)
		if !strings.Contains(line, "outcome=refused status=200") || !strings.HasSuffix(line, ` reason="a prompt is open"`) {
			t.Errorf("%s: audit line = %q", c.route, line)
		}
	}
}

// A respond that pressed a key and could not verify it names the option in the
// prompt's own words. That is the session's text: the log gets the outcome only.
func TestAnUnverifiedRespondKeepsThePromptsWordsOutOfTheLog(t *testing.T) {
	line := auditedReceipt(t, fleet.DeliveryReceipt{Outcome: fleet.OutcomeUnknown,
		Reason: "chose option 1 (delete the build folder); the prompt is still on screen"},
		"respond", "send", `{"choice":1}`)
	if !strings.Contains(line, "outcome=unknown status=200") {
		t.Errorf("audit line = %q, want outcome=unknown", line)
	}
	if strings.Contains(line, "reason=") || strings.Contains(line, "build folder") {
		t.Errorf("audit line carries the prompt's words: %q", line)
	}
}
