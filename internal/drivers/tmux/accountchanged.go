package tmux

import (
	"context"
	"slices"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// Continuing past the account-changed dialog by itself (muster #735). The
// service asks for a pass only where the machine's configuration says to; this
// file finds the dialogs, chooses the option, and keeps the mark that stops a
// second answer. Which sessions it may answer for is accountbind.go's
// accountChangeAllowed.

var _ driver.AccountChangeContinuer = (*Driver)(nil)

// accountDialogsDocument is the state document holding the answered dialogs.
const accountDialogsDocument = "account-dialogs"

// accountDialog is one dialog of one session run. The nonce alone is not unique:
// two sessions changing between the same two accounts draw the same words, and
// so does a later run of one of them. The pane and its start time follow a
// rename and separate both.
type accountDialog struct {
	Pane    string    `json:"pane"`
	Started time.Time `json:"started"`
	Nonce   string    `json:"nonce"`
}

func (a accountDialog) same(b accountDialog) bool {
	return a.Pane == b.Pane && a.Nonce == b.Nonce && a.Started.Equal(b.Started)
}

type accountDialogsFile struct {
	Answered []accountDialog `json:"answered,omitempty"`
}

func (d *Driver) loadAccountDialogs() {
	if d.store == nil {
		return
	}
	var f accountDialogsFile
	found, err := d.store.Load(accountDialogsDocument, &f)
	d.mu.Lock()
	defer d.mu.Unlock()
	switch {
	case err != nil:
		// Which dialogs were answered is unknown, so this process answers none.
		d.accountClaimsUnread = true
	case found:
		d.accountClaims = f.Answered
	}
}

func (d *Driver) accountDialogAnswered(k accountDialog) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.ContainsFunc(d.accountClaims, k.same)
}

// claimAccountDialog records, on disk, that k is about to be answered. It is
// false when that could not be done, or was done already: no key is sent then.
func (d *Driver) claimAccountDialog(k accountDialog) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.store == nil || d.accountClaimsUnread || slices.ContainsFunc(d.accountClaims, k.same) {
		return false
	}
	next := append(slices.Clone(d.accountClaims), k)
	if err := d.store.Save(accountDialogsDocument, accountDialogsFile{Answered: next}); err != nil {
		return false
	}
	d.accountClaims = next
	return true
}

// releaseAccountDialog takes a mark back, for an answer that sent no key.
func (d *Driver) releaseAccountDialog(k accountDialog) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.accountClaims = slices.DeleteFunc(slices.Clone(d.accountClaims), k.same)
	_ = d.store.Save(accountDialogsDocument, accountDialogsFile{Answered: d.accountClaims})
}

// pruneAccountDialogs forgets the dialogs of session runs that are gone. Only
// for a listing that was complete.
func (d *Driver) pruneAccountDialogs(rows []paneRow) {
	gone := func(k accountDialog) bool {
		return !slices.ContainsFunc(rows, func(r paneRow) bool {
			return r.paneID == k.Pane && r.created.Equal(k.Started)
		})
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for k := range d.accountSkips {
		if gone(k) {
			delete(d.accountSkips, k)
		}
	}
	if d.store == nil || d.accountClaimsUnread || !slices.ContainsFunc(d.accountClaims, gone) {
		return
	}
	next := slices.DeleteFunc(slices.Clone(d.accountClaims), gone)
	if err := d.store.Save(accountDialogsDocument, accountDialogsFile{Answered: next}); err == nil {
		d.accountClaims = next
	}
}

// newAccountSkip is true the first time k is left alone for why.
func (d *Driver) newAccountSkip(k accountDialog, why driver.AccountChangeReason) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.accountSkips[k] == why {
		return false
	}
	if d.accountSkips == nil {
		d.accountSkips = map[accountDialog]driver.AccountChangeReason{}
	}
	d.accountSkips[k] = why
	return true
}

// accountChangeChoice is the number of the one option that both continues and
// stops the question being asked again, or 0 when the dialog does not offer
// exactly one the service may press. The highlighted option is never it: on this
// dialog that one exits.
func accountChangeChoice(p *fleet.SessionPrompt, shape menuShape) int {
	if p == nil || p.Kind != fleet.PromptAccountChanged || shape.unnumbered {
		return 0
	}
	choice, matches := 0, 0
	for i, o := range p.Options {
		label := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(o), "’", "'"))
		if !strings.Contains(label, "continue") || !strings.Contains(label, "don't ask again") {
			continue
		}
		matches++
		if strings.HasPrefix(label, accountContinuePrefix) {
			choice = i + 1
		}
	}
	if matches != 1 || choice == p.Selected {
		return 0
	}
	return choice
}

// ContinueAccountChanges implements driver.AccountChangeContinuer.
func (d *Driver) ContinueAccountChanges(ctx context.Context) ([]driver.AccountChangeResult, error) {
	if !d.buildsClaudeArgv {
		return nil, nil
	}
	ctx = driver.WithPassReason(ctx, driver.PassAccount)
	listCtx, cancel := d.bounded(ctx)
	rows, captures, err := d.enumerateScreensReusing(listCtx, driver.PassAccount, nil)
	cancel()
	complete := err == nil
	// With the default server unread, what was listed is still looked at.
	if err != nil && !isDefaultUnread(err) {
		return nil, err
	}

	var out []driver.AccountChangeResult
	for _, r := range rows {
		if ctx.Err() != nil {
			break
		}
		capture, read := captures[r.paneID]
		if r.dead || !read {
			continue
		}
		p, shape := readPrompt(capture.screen())
		if p == nil || p.Kind != fleet.PromptAccountChanged {
			continue
		}
		key := accountDialog{Pane: r.paneID, Started: r.created, Nonce: p.Nonce}
		if d.accountDialogAnswered(key) {
			continue
		}
		if res, report := d.continueAccountChange(ctx, r, key, p, shape); report {
			out = append(out, res)
		}
	}
	if complete {
		d.pruneAccountDialogs(rows)
	}
	return out, nil
}

// continueAccountChange answers one dialog, or says why not. report is false for
// a dialog already reported as left alone for this reason.
func (d *Driver) continueAccountChange(ctx context.Context, r paneRow, key accountDialog, p *fleet.SessionPrompt, shape menuShape) (res driver.AccountChangeResult, report bool) {
	res.ID = r.session
	left := func(why driver.AccountChangeReason) (driver.AccountChangeResult, bool) {
		res.Reason = why
		return res, d.newAccountSkip(key, why)
	}
	choice := accountChangeChoice(p, shape)
	if choice == 0 {
		return left(driver.AccountChangeNoOption)
	}
	if why := d.accountChangeAllowed(r, p.Options[choice-1]); why != "" {
		return left(why)
	}

	claimed := false
	var why driver.AccountChangeReason
	// The answer goes the way any caller's respond goes. The guard repeats every
	// condition on the capture the key is sent on, and takes the mark there.
	guard := func(row paneRow, now *fleet.SessionPrompt, nowShape menuShape) string {
		switch {
		case row.paneID != key.Pane || !row.created.Equal(key.Started):
			why = driver.AccountChangeRefused
		case accountChangeChoice(now, nowShape) != choice:
			why = driver.AccountChangeNoOption
		default:
			why = d.accountChangeAllowed(row, now.Options[choice-1])
		}
		if why == "" {
			if claimed = d.claimAccountDialog(key); !claimed {
				why = driver.AccountChangeNotRecorded
			}
		}
		return string(why)
	}
	// Ending the pass stops it before the next session, never halfway through an
	// answer; the answer is bounded on its own.
	receipt, err := unansweredAsReceipt(d.answerDialog(context.WithoutCancel(ctx), fleet.Request{},
		fleet.SessionRef{Machine: d.machine, ID: r.session},
		fleet.Response{Choice: choice, Nonce: p.Nonce}, guard))
	switch {
	case !claimed:
		// Nothing was marked, so no key was sent.
		if why == "" {
			why = driver.AccountChangeRefused
		}
		return left(why)
	case err == nil && receipt.Outcome == fleet.OutcomeRefused:
		d.releaseAccountDialog(key)
		return left(driver.AccountChangeRefused)
	case err != nil:
		// The key may have gone: the mark stays.
		res.Outcome = fleet.OutcomeUnknown
	default:
		// The receipt's reason quotes the option, addresses included, so only
		// the outcome is passed on.
		res.Outcome = receipt.Outcome
	}
	return res, true
}
