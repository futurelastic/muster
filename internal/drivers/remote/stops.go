package remote

import (
	"context"
	"fmt"
	"net/http"
	"net/url"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// The two calls the machines of a request make to each other about a stop
// (muster #718). Both paths name the machine that SENT the request, whose id it is.

// RelayStop tells the peer that a session of this machine stopped without
// answering a request the peer sent.
func (d *Driver) RelayStop(ctx context.Context, req fleet.Request, request, reason string) error {
	ctx, cancel := d.bounded(ctx)
	defer cancel()
	path := fmt.Sprintf("/v1/machines/%s/requests/%s/stop", url.PathEscape(string(d.machine)), url.PathEscape(request))
	var ack fleet.Ack
	return d.olderBuild(d.do(ctx, req, http.MethodPost, path, map[string]string{"reason": reason}, &ack), "stop")
}

// FinalMessage asks the peer what it kept as the answer to a request origin sent
// there.
func (d *Driver) FinalMessage(ctx context.Context, req fleet.Request, origin fleet.MachineId, request string) (fleet.FinalMessage, error) {
	ctx, cancel := d.bounded(ctx)
	defer cancel()
	path := fmt.Sprintf("/v1/machines/%s/requests/%s/final-message", url.PathEscape(string(origin)), url.PathEscape(request))
	var out fleet.FinalMessage
	if err := d.olderBuild(d.do(ctx, req, http.MethodGet, path, nil, &out), "final-message"); err != nil {
		return fleet.FinalMessage{}, err
	}
	return out, nil
}

// olderBuild says "unsupported" where the peer has no such route.
func (d *Driver) olderBuild(err error, route string) error {
	if err == nil || !routeMissing(err) {
		return err
	}
	return &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: d.machine,
		Message: fmt.Sprintf("peer %s has no %s route (older build)", d.machine, route)}
}

var _ driver.StopRelayer = (*Driver)(nil)
