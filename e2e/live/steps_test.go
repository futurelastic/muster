//go:build live

package live

// The steps the cells that make sessions of their own share.

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/futurelastic/muster/e2e/live/internal/kit"
)

// settleFor is how long a session has to read idle without a break before
// nothing more is taken to be coming.
const settleFor = 6 * time.Second

// drop closes the session the cell talks to.
func (c *cellState) drop(ctx context.Context) error {
	id := c.id()
	if err := c.h.sessions.Close(ctx, c.cell.Target, id); err != nil {
		return err
	}
	delete(c.h.opened, id)
	c.sessions = removeString(c.sessions, id)
	c.caseCreated = removeString(c.caseCreated, id)
	c.sess = nil
	return nil
}

func (c *cellState) state(ctx context.Context) (kit.State, error) {
	sess, err := c.h.sessions.Get(ctx, c.cell.Target, c.id())
	if err != nil {
		return kit.State{}, err
	}
	return sess.State, nil
}

func (c *cellState) send(ctx context.Context, text string) (*kit.Receipt, error) {
	rec, err := c.h.sessions.Send(ctx, c.cell.Target, c.id(), text)
	if err != nil {
		return nil, err
	}
	return rec, checkReceipt(rec)
}

func (c *cellState) interrupt(ctx context.Context) error {
	resp, err := c.h.entry.Post(ctx, sessionPath(c.cell.Target, c.id())+"/interrupt", nil)
	if err != nil {
		return err
	}
	if resp.Status != 200 && resp.Status != 202 {
		if gerr := kit.GrantRefusal(resp.Status, resp.Body, c.relayed()); gerr != nil {
			return gerr
		}
		return fmt.Errorf("interrupt: unexpected status %d: %s", resp.Status, kit.ErrorReason(resp.Body))
	}
	return nil
}

// settle waits until the session has read idle without a break: a send the
// service writes again after an interrupt starts a turn of its own.
func (c *cellState) settle(ctx context.Context) error {
	deadline := time.Now().Add(replyTimeout)
	var since time.Time
	for time.Now().Before(deadline) {
		st, err := c.state(ctx)
		if err != nil {
			return err
		}
		switch {
		case !idle(st):
			since = time.Time{}
		case since.IsZero():
			since = time.Now()
		case time.Since(since) >= settleFor:
			return nil
		}
		if !sleepCtx(ctx, time.Second) {
			return ctx.Err()
		}
	}
	return fmt.Errorf("the session did not stay idle for %s within %s", settleFor, replyTimeout)
}

// entries reads the session's record.
func (c *cellState) entries(ctx context.Context) ([]kit.Entry, error) {
	body, status, err := c.recordBody(ctx)
	if err != nil {
		return nil, err
	}
	if status != 200 {
		if gerr := kit.GrantRefusal(status, body, c.relayed()); gerr != nil {
			return nil, gerr
		}
		return nil, fmt.Errorf("record: unexpected status %d: %s", status, kit.ErrorReason(body))
	}
	var page struct {
		Messages []kit.Entry `json:"messages"`
	}
	if err := json.Unmarshal(body, &page); err != nil {
		return nil, fmt.Errorf("record: %w", err)
	}
	return page.Messages, nil
}
