package service

import (
	"context"
	"net/http"
	"net/http/httptest"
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
}

// queuedSendDriver accepts a send without refusing it.
type queuedSendDriver struct{ stub.Driver }

func (d *queuedSendDriver) Send(ctx context.Context, req fleet.Request, ref fleet.SessionRef, text string, opts driver.SendOptions) (fleet.DeliveryReceipt, error) {
	return fleet.DeliveryReceipt{Outcome: fleet.OutcomeQueued}, nil
}
