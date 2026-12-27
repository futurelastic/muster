package remote

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// The two calls between machines about what a session sent (muster #739).

// Sent reads what a session of the peer sent.
func (d *Driver) Sent(ctx context.Context, req fleet.Request, ref fleet.SessionRef, limit int) (fleet.SentPage, error) {
	ctx, cancel := d.bounded(ctx)
	defer cancel()
	q := url.Values{"limit": {strconv.Itoa(limit)}}
	if want := req.Expect.StartedAt; want != nil {
		q.Set("startedAt", want.UTC().Format(time.RFC3339Nano))
	}
	path := fmt.Sprintf("/v1/machines/%s/sessions/%s/sent?%s",
		url.PathEscape(string(d.machine)), url.PathEscape(ref.ID), q.Encode())
	var out fleet.SentPage
	if err := d.olderBuild(d.do(ctx, req, http.MethodGet, withRuntimeHint(req, path), nil, &out), "sent"); err != nil {
		return fleet.SentPage{}, err
	}
	return out, nil
}

// RelayOutcome tells the peer how a message one of its sessions sent ended.
func (d *Driver) RelayOutcome(ctx context.Context, req fleet.Request, message string, report fleet.SentReport) error {
	ctx, cancel := d.bounded(ctx)
	defer cancel()
	path := fmt.Sprintf("/v1/machines/%s/sent/%s/outcome", url.PathEscape(string(d.machine)), url.PathEscape(message))
	var ack fleet.Ack
	return d.olderBuild(d.do(ctx, req, http.MethodPost, path, report, &ack), "sent outcome")
}

var (
	_ driver.SentReader     = (*Driver)(nil)
	_ driver.OutcomeRelayer = (*Driver)(nil)
)
