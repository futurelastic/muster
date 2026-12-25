package tmux

import (
	"context"
	"errors"
	"slices"
	"sort"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// The driver's half of a resume (muster #623): the facts about which sessions a
// usage limit cut off, and the claim that stops one being sent to twice for one
// refusal. A claim is keyed on the conversation and the refusal, not on the
// session's cut-off entry: that entry is forgotten with the process, while a
// session closed and resumed as a new one reads the same refusal from the same
// conversation.

var _ driver.QuotaResumer = (*Driver)(nil)

// CutOffs implements driver.QuotaResumer.
func (d *Driver) CutOffs() []driver.CutOff {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []driver.CutOff
	for id, c := range d.cutOffs {
		if !c.observed || !c.live() {
			continue
		}
		cut := driver.CutOff{
			ID: id, StartedAt: c.created, Credential: c.credential, Refusal: c.refusal,
			Claimed: d.claimIndexLocked(c) >= 0,
		}
		if !c.resetsAt.IsZero() {
			at := c.resetsAt
			cut.ResetsAt = &at
		}
		out = append(out, cut)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Refusal.Equal(out[j].Refusal) {
			return out[i].Refusal.Before(out[j].Refusal)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// QuotaBlocks implements driver.QuotaResumer.
func (d *Driver) QuotaBlocks() []fleet.QuotaBlock { return d.quotaBlocks() }

var (
	errClaimGone    = errors.New("the session's cut-off is no longer there to claim")
	errClaimed      = errors.New("this refusal has already been resumed once")
	errClaimNoStore = errors.New("this machine keeps no state directory, so a claim would not survive a restart")
)

// resumeClaim is one refusal a resume has been spent on.
type resumeClaim struct {
	Conversation string    `json:"conversation"`
	Refusal      time.Time `json:"refusal"`
}

// resumeClaimMemory is how long after its refusal a claim is kept once no
// cut-off it matches is remembered: longer than a person's call reaches back.
const resumeClaimMemory = 9 * 24 * time.Hour

// claimIndexLocked is where c's refusal is claimed, or -1. Caller holds d.mu.
func (d *Driver) claimIndexLocked(c *quotaCutOff) int {
	return slices.IndexFunc(d.resumeClaims, func(x resumeClaim) bool {
		return x.Conversation == c.conversation && x.Refusal.Equal(c.refusal)
	})
}

// keptClaimsLocked is a copy of the claims still worth keeping: the recent
// ones, and any that a remembered cut-off matches, however old. A limit that
// comes back every day keeps a session in the automatic trigger's reach long
// after its refusal. Caller holds d.mu.
func (d *Driver) keptClaimsLocked() []resumeClaim {
	horizon := d.now().Add(-resumeClaimMemory)
	return slices.DeleteFunc(slices.Clone(d.resumeClaims), func(x resumeClaim) bool {
		if !x.Refusal.Before(horizon) {
			return false
		}
		for _, c := range d.cutOffs {
			if c.conversation == x.Conversation && c.refusal.Equal(x.Refusal) {
				return false
			}
		}
		return true
	})
}

// ClaimResume implements driver.QuotaResumer.
func (d *Driver) ClaimResume(id string, startedAt, refusal time.Time) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	c := d.cutOffs[id]
	if c == nil || !c.observed || c.conversation == "" || !c.live() || !c.created.Equal(startedAt) || !c.refusal.Equal(refusal) {
		return errClaimGone
	}
	if d.claimIndexLocked(c) >= 0 {
		return errClaimed
	}
	if d.store == nil {
		return errClaimNoStore
	}
	before := d.resumeClaims
	d.resumeClaims = append(d.keptClaimsLocked(), resumeClaim{Conversation: c.conversation, Refusal: c.refusal})
	if err := d.saveQuotaLocked(); err != nil {
		d.resumeClaims = before
		return err
	}
	return nil
}

// ReleaseResume implements driver.QuotaResumer.
func (d *Driver) ReleaseResume(id string, startedAt, refusal time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	c := d.cutOffs[id]
	if c == nil || !c.created.Equal(startedAt) || !c.refusal.Equal(refusal) {
		return
	}
	if i := d.claimIndexLocked(c); i >= 0 {
		d.resumeClaims = slices.Delete(slices.Clone(d.resumeClaims), i, i+1)
		_ = d.saveQuotaLocked()
	}
}

// ResumeVerdict implements driver.QuotaResumer.
func (d *Driver) ResumeVerdict(ctx context.Context, id string, since time.Time) (driver.ResumeVerdict, error) {
	listCtx, cancel := d.bounded(ctx)
	defer cancel()
	rows, err := d.enumerateRowsOf(listCtx, driver.PassReasonOf(ctx, driver.PassResume), id)
	if err != nil {
		return driver.ResumePending, err
	}
	for _, r := range rows {
		if r.session != id {
			continue
		}
		path, ok := d.quotaRecordPathFor(listCtx, r)
		if !ok {
			return driver.ResumePending, nil
		}
		f, v := latestServedEntry(path)
		switch {
		case !f.at.After(since):
		case v == recordCleanTurn:
			return driver.ResumeServed, nil
		case v == recordAPIError && f.category == "rate_limit":
			return driver.ResumeRefused, nil
		}
		return driver.ResumePending, nil
	}
	return driver.ResumePending, nil
}
