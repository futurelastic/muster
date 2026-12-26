package opencode

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	fleet "github.com/futurelastic/muster"
)

// A session is renamed by the service, which holds its name (muster #872): the
// id is the runtime's own and never moves. The runtime does keep a title, and
// this file brings that along.

// FixedIDs: a session keeps the id its runtime gave it (driver.FixedIDHolder).
func (d *Driver) FixedIDs() bool { return true }

// SyncTitle sets the runtime's title of session ref.ID to ref.Name and reads it
// back (driver.TitleSyncer). synced is said only when the runtime's own record
// carries the title. Measured on 1.19.6 (the update answers 200) and on 2.6.6
// (204): both take `{"title": …}` and read it back.
//
// A parked session is not started for a title: a process is a cost the caller
// did not ask for, and renaming again after its next input sets it.
func (d *Driver) SyncTitle(ctx context.Context, _ fleet.Request, ref fleet.SessionRef) fleet.TitleSync {
	failed := func(why string) fleet.TitleSync {
		return fleet.TitleSync{Status: fleet.TitleFailed, Evidence: "the runtime's title was not changed: " + why}
	}
	title := ref.Name
	if strings.TrimSpace(title) == "" {
		return failed("there is no title to set")
	}
	unlock := d.lockSession(ref.ID)
	defer unlock()
	known, ok := d.wasSeen(ref.ID)
	if !ok {
		return failed("this session is no longer held")
	}
	if known.srv == nil {
		return failed("this session is listed but not running")
	}
	switch d.phaseOf(known.srv) {
	case phaseParked:
		return failed("this session is parked, and a title does not start its process")
	case phaseExited:
		return failed("this session's process has exited")
	case phaseWedged:
		return failed("this session's process is being replaced")
	}
	ctx, cancel := d.bounded(ctx)
	defer cancel()

	path := "/session/" + url.PathEscape(ref.ID)
	// A request that ran out of time may still be applied, so it is pending.
	unconfirmed := func(step string, err error) fleet.TitleSync {
		if ctx.Err() != nil {
			return fleet.TitleSync{Status: fleet.TitlePending,
				Evidence: fmt.Sprintf("the runtime did not answer the %s in time; rename to the same name to try again", step)}
		}
		return failed(err.Error())
	}
	err := d.do(ctx, known.srv, "PATCH", path, map[string]any{"title": title}, nil)
	// The kept idle answer holds the old title, and would be written back.
	d.forgetIdle(known.srv, ref.ID)
	if err != nil {
		return unconfirmed("title change", err)
	}
	var sess wireSession
	if err := d.do(ctx, known.srv, "GET", path, nil, &sess); err != nil {
		return unconfirmed("read of the title", err)
	}
	if sess.Title != title {
		return failed(fmt.Sprintf("the runtime accepted the change and reads back the title %q", sess.Title))
	}
	d.refreshSeen(ref.ID, func(k *knownSession) { k.name = title })
	d.keepTitle(ref.ID, title)
	return fleet.TitleSync{Status: fleet.TitleSynced, Evidence: "the runtime reads the title back as given"}
}

// keepTitle writes a changed title into the session's record, so a restart lists
// it before it has read the session again. A write that fails costs only that:
// the service keeps the name itself.
func (d *Driver) keepTitle(id, title string) {
	if d.store == nil || d.shared != nil {
		return
	}
	rec := d.store.load(id)
	if rec == nil {
		return
	}
	rec.Name = title
	if err := d.store.write(rec); err != nil {
		d.say("opencode: session %s: keeping its new title: %v", id, err)
	}
}
