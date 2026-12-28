package codex

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/logtext"
)

// The models (ADR 901 § 3). Codex takes a model it does not have without a word, so a
// create's is checked against the list of the session's own server. The newest list is
// kept beside the register, for a client that asks before any session runs.
//
// Before a first create no session has a server to ask, and a picker would have nothing
// to offer for the very create that fills the list. So after a start of the service one
// server is asked on a free seat (muster #998): the seat is borrowed from the register as
// a create takes one, there is no thread and no prompt, and the server is stopped and the
// seat emptied afterwards. Whoever needs the seats ends the read first (keepSeats). Where
// no account is signed in, the server of a sign-in is asked before it stops (login.go).
//
// A service runs for weeks, so the same read is made again when the list is half a day
// old, and it is at most a day old while the reads work (muster #1003; internal/refresh).

// modelsName is the state document (models.json).
const modelsName = "models"

// maker is who makes the models this runtime lists (muster #997).
const maker = "openai"

type model struct {
	ID      string
	Name    string // the server's display name (muster #997), "" where it gave none
	Hidden  bool
	Default bool
	Efforts []string
}

// readModels asks the server for its models, hidden ones included: those it takes too.
func (c *conn) readModels(ctx context.Context) ([]model, error) {
	var out []model
	params := map[string]any{"includeHidden": true}
	for {
		var page struct {
			Data []struct {
				Model   string `json:"model"`
				Name    string `json:"displayName"`
				Hidden  bool   `json:"hidden"`
				Default bool   `json:"isDefault"`
				Efforts []struct {
					Effort string `json:"reasoningEffort"`
				} `json:"supportedReasoningEfforts"`
			} `json:"data"`
			Next *string `json:"nextCursor"`
		}
		if err := c.call(ctx, "model/list", params, &page); err != nil {
			return nil, err
		}
		for _, m := range page.Data {
			got := model{ID: m.Model, Name: m.Name, Hidden: m.Hidden, Default: m.Default, Efforts: []string{}}
			for _, e := range m.Efforts {
				got.Efforts = append(got.Efforts, e.Effort)
			}
			out = append(out, got)
		}
		if page.Next == nil || *page.Next == "" {
			return out, nil
		}
		params["cursor"] = *page.Next
	}
}

// reader holds the seat such a read borrows. It has the shape of a session's key, which is
// random, so that an older build takes a seat it finds held by it for a create that never
// finished, and frees it.
const reader = "00000000000000000000000000000998"

// borrowed is a read of the list that is under way on a seat.
type borrowed struct {
	stop context.CancelFunc
	back chan struct{} // closed once the seat is the register's again
}

var errNoModels = errors.New("the server listed no model")

// fromThisRun reports whether this run of the service has had a list from a server. One
// that only an earlier run kept is read again. The caller has d.mu.
func (d *Driver) fromThisRun() bool { return d.models.Source != "" && !d.models.Stored }

// listDue reports whether the list is to be read: this run has had none, or the one it
// had is old. The caller has d.mu.
func (d *Driver) listDue() bool {
	return !d.fromThisRun() || d.now().Round(0).Sub(*d.models.ReadAt) >= d.limits.list.Every
}

// keepListFresh looks, for as long as the service runs, whether a read is due. It looks
// often and reads seldom: a look costs nothing, and a home may be free only for a while.
func (d *Driver) keepListFresh() {
	defer d.wg.Done()
	for {
		if _, ok := d.limits.list.Await(d.ctx, d.now, d.now().Round(0).Add(d.limits.list.Check), nil); !ok {
			return
		}
		d.readListSoon()
	}
}

// readListSoon starts the read in the background, where one is due, none has failed within
// the last hour and nobody keeps the seats. It waits for nothing.
func (d *Driver) readListSoon() {
	d.mu.Lock()
	defer d.mu.Unlock()
	// `muster compat` counts the servers its own checks start.
	if d.closed || d.candidate != nil || d.keeping > 0 || d.reading != nil || !d.listDue() ||
		!d.listFailed.IsZero() && d.now().Round(0).Sub(d.listFailed) < d.limits.list.Retry {
		return
	}
	ctx, stop := context.WithCancel(d.ctx)
	r := &borrowed{stop: stop, back: make(chan struct{})}
	d.reading = r
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		defer stop()
		err := d.readOnSeat(ctx)
		// A read that was ended, by the end of the service or for its seat, did not fail.
		if err != nil && !errors.Is(err, errNoSpareSeat) && ctx.Err() == nil {
			d.listNotRead(err)
		}
		d.mu.Lock()
		d.reading = nil
		d.mu.Unlock()
		close(r.back)
	}()
}

// keepSeats ends a read that has a seat and lets none take one until done is called, so
// that nobody finds a seat gone, or an account held, for the read's sake.
func (d *Driver) keepSeats() (done func()) {
	d.mu.Lock()
	d.keeping++
	r := d.reading
	d.readEnded = d.readEnded || r != nil
	d.mu.Unlock()
	if r != nil {
		r.stop()
		<-r.back
	}
	return func() {
		d.mu.Lock()
		d.keeping--
		again := d.keeping == 0 && d.readEnded
		if again {
			d.readEnded = false
		}
		d.mu.Unlock()
		if again {
			d.readListSoon() // the one that was ended is still owed
		}
	}
}

// readOnSeat asks a server of its own, on a free seat of the default account or else of
// another. errNoSpareSeat: there is none to ask on.
func (d *Driver) readOnSeat(ctx context.Context) (err error) {
	doc := d.seats.view()
	accounts := []string{doc.defaultAccount()}
	for _, a := range doc.Accounts {
		accounts = append(accounts, a.ID)
	}
	i := slices.IndexFunc(accounts, func(id string) bool { return id != "" && d.seats.spare(id) != "" })
	if i < 0 {
		return errNoSpareSeat
	}
	seat, err := d.seats.take(reader, accounts[i])
	if err != nil {
		return err
	}
	// The seat stays marked as one nothing was started on: the server has no thread, so
	// it runs no tool, and it ends with its pipes.
	defer func() {
		if back := d.seats.giveBack(seat.ID, reader); err == nil {
			err = back
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, d.limits.start)
	defer cancel()
	dir := d.seats.seatDir(seat.ID)
	if err := emptySeat(ctx, dir, d.seats.remove); err != nil {
		return err
	}
	if err := writeSettings(dir, "", d.candidate); err != nil {
		return err
	}
	srv, err := startServer(ctx, d.pkg, dir, d.limits.stop, d.candidate)
	if err != nil {
		return err
	}
	defer srv.stop(d.limits.stop)
	return d.readList(ctx, srv.conn)
}

// readList asks a server that has no session for its models and keeps them. A list with
// nothing in it replaces none.
func (d *Driver) readList(ctx context.Context, c *conn) error {
	ctx, cancel := context.WithTimeout(ctx, d.limits.models)
	defer cancel()
	all, err := c.readModels(ctx)
	if err == nil && len(all) == 0 {
		err = errNoModels
	}
	if err != nil {
		return err
	}
	d.keepModels(all)
	return nil
}

// listNotRead leaves the list as it is, until the read an hour later, or a sign-in or a
// create, gets one. It is said once, until a list has been read.
func (d *Driver) listNotRead(err error) {
	d.mu.Lock()
	first := d.listFailed.IsZero()
	d.listFailed = d.now().Round(0)
	d.mu.Unlock()
	if first {
		d.logf("codex: the list of models could not be read, and stays as it is until it is tried again in an hour, or a sign-in or a create reads it: %s",
			logtext.Text(bareCause(err), logMax))
	}
}

// checkModel reads the list, keeps it, and refuses a model or an effort the server does
// not have. A list that cannot be read refuses only a create that named one.
func (d *Driver) checkModel(ctx context.Context, l *link, name, effort string) error {
	outer := ctx
	ctx, cancel := context.WithTimeout(ctx, d.limits.models)
	defer cancel()
	all, err := l.readModels(ctx)
	if err == nil && len(all) > 0 {
		d.keepModels(all)
	}
	switch {
	case outer.Err() != nil:
		return outer.Err()
	case l.over():
		return errServerGone
	case name == "" && effort == "":
		return nil
	case err != nil || len(all) == 0:
		return &gateError{kind: fleet.ErrorUnreachable, again: true,
			text: "Codex could not say which models it has, so the model or effort this create names could not be checked"}
	}
	i := slices.IndexFunc(all, func(m model) bool { return m.ID == name || (name == "" && m.Default) })
	switch {
	case i < 0 && name != "":
		return &gateError{kind: fleet.ErrorInvalid, text: "the codex runtime has no model " + quoted(name) + "; it has " + shownModels(all)}
	case i < 0:
		return &gateError{kind: fleet.ErrorInvalid, text: "Codex names no default model, so an effort needs a model beside it"}
	case effort != "" && !slices.Contains(all[i].Efforts, effort):
		return &gateError{kind: fleet.ErrorInvalid,
			text: "the model " + quoted(all[i].ID) + " does not take the effort " + quoted(effort) + "; it takes " + strings.Join(all[i].Efforts, ", ")}
	}
	return nil
}

func quoted(s string) string { return `"` + clip(s, 80) + `"` }

func shownModels(all []model) string {
	var names []string
	for _, m := range all {
		if !m.Hidden {
			names = append(names, m.ID)
		}
	}
	return strings.Join(names, ", ")
}

func (d *Driver) keepModels(all []model) {
	at := d.now().UTC()
	got := fleet.RuntimeModels{Source: fleet.ModelsFromRuntime, ReadAt: &at, IDs: []string{}, Efforts: map[string][]string{},
		Labels: map[string]string{}, Makers: map[string]string{}}
	for _, m := range all {
		if m.Hidden {
			continue
		}
		got.IDs = append(got.IDs, m.ID)
		got.Efforts[m.ID] = m.Efforts
		got.Makers[m.ID] = maker
		if m.Name != "" {
			got.Labels[m.ID] = m.Name
		}
		if m.Default {
			got.Default = &m.ID
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.models, d.listFailed = got, time.Time{}
	if err := d.seats.store.Save(modelsName, got); err != nil {
		d.logf("codex: the list of models could not be kept: %s", logtext.Text(bareCause(err), logMax))
	}
}

// loadModels is the list an earlier run of the service kept.
func (d *Driver) loadModels() {
	var got fleet.RuntimeModels
	if found, err := d.seats.store.Load(modelsName, &got); err == nil && found && got.Source == fleet.ModelsFromRuntime {
		got.Stored = true
		d.models = got
	}
}

// Models implements driver.ModelsReporter, from what a server last said.
func (d *Driver) Models() fleet.RuntimeModels {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.models.Source == "" {
		return fleet.NoModels()
	}
	return d.models
}

// pins say what became of the model and effort a create named: the server's own word for
// the thread's settings, once it has given one.
func pins(rec record, v *view) *fleet.PinOutcome {
	b := rec.Start
	if b == nil || (b.Model == "" && b.Effort == "") {
		return nil
	}
	pin := func(asked, used string) *fleet.PinResult {
		switch {
		case asked == "":
			return nil
		case b.SwitchedAt != "" && b.SwitchedAt == v.newest():
			return fleet.PinUnresolved(asked, "it was switched and goes with the session's next turn")
		case v.Model == "":
			return fleet.PinUnresolved(asked, "it was checked against the server's list and goes with every turn; the server has not named the thread's settings yet")
		}
		return fleet.PinResolved(asked, used, asked == used, fleet.PinObserved, "the server named it as the thread's setting")
	}
	return &fleet.PinOutcome{Model: pin(b.Model, v.Model), Effort: pin(b.Effort, v.Effort)}
}
