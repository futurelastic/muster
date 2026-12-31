package acp

import (
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/logtext"
	"github.com/futurelastic/muster/internal/privfs"
)

// The models (ADR 805 § 1). The protocol lists them only in what a new session
// gives, so after a start of the service one scratch session is opened, the list
// it gives is kept, and everything of it is removed. A model's effort levels are
// listed only while it is chosen, so the scratch session chooses each in turn. It is started and guarded as
// any session is, is given no tool and no prompt, and is never one of the
// driver's sessions. Its record never gets an id, so a start of the service
// removes what a stopped one left.
//
// A service runs for weeks, so the list is read again when it is half a day old,
// and it is at most a day old while the reads work (muster #1003;
// internal/refresh).

// modelsName is the state document (models.json), beside the sessions' folder.
const modelsName = "models"

// keptModels is the newest list, for the next run of the service. It holds only
// for the profile and the binary it was read from.
type keptModels struct {
	Profile string              `json:"profile"`
	Binary  string              `json:"binary"`
	Models  fleet.RuntimeModels `json:"models"`
}

// Models implements driver.ModelsReporter, from what a probe last read.
func (d *Driver) Models() fleet.RuntimeModels {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.models.Source == "" {
		return fleet.NoModels()
	}
	got := d.models
	got.IDs = slices.Clone(got.IDs)
	got.Labels, got.Makers = maps.Clone(got.Labels), maps.Clone(got.Makers)
	if got.Efforts != nil {
		got.Efforts = map[string][]string{}
		for id, levels := range d.models.Efforts {
			got.Efforts[id] = slices.Clone(levels)
		}
	}
	return got
}

// loadModels is the list an earlier run of the service kept.
func (d *Driver) loadModels() {
	var kept keptModels
	found, err := d.modelStore.Load(modelsName, &kept)
	if err != nil {
		d.logf("%s: the kept list of models cannot be read: %s", d.runtime, logtext.Text(bareCause(err), logMax))
		return
	}
	if !found || kept.Profile != d.profileName || kept.Binary != d.binary || kept.Models.Source != fleet.ModelsFromRuntime {
		return
	}
	kept.Models.Stored = true
	d.models = kept.Models
}

// modelOption is the setting of a session that chooses its model.
func modelSetting(options []configOption) (configOption, bool) {
	i := slices.IndexFunc(options, func(o configOption) bool { return o.Category == "model" || o.ID == "model" })
	if i < 0 {
		return configOption{}, false
	}
	return options[i], true
}

// listed adds the values of choices and of their groups to ids, each once and in
// their order. One the journal shows with a secret's name in its place is not the
// model's id, and is counted instead.
func listed(choices []configChoice, ids []string, masked int) ([]string, int) {
	for _, c := range choices {
		switch {
		case c.Value == "" || slices.Contains(ids, c.Value):
		case strings.Contains(c.Value, "[secret:"):
			masked++
		default:
			ids = append(ids, c.Value)
		}
		ids, masked = listed(c.Options, ids, masked)
	}
	return ids, masked
}

// modelNames adds to names what the agent calls each value of choices and of
// their groups, the first name a value is given. A name the journal shows with a
// secret's name in its place is not the agent's, and is left out.
func modelNames(choices []configChoice, names map[string]string) {
	for _, c := range choices {
		var name string
		if c.Value != "" && names[c.Value] == "" && json.Unmarshal(c.Name, &name) == nil &&
			name != "" && !strings.Contains(name, "[secret:") {
			names[c.Value] = name
		}
		modelNames(c.Options, names)
	}
}

// keepModels makes what a new session offers the list, read at at. No default is
// named: a working folder's own configuration may choose another model than the
// scratch session's. at is the caller's stamp, so that the time the list carries
// and the time nextRead waits from are one read of the clock, not two.
func (d *Driver) keepModels(options []configOption, efforts map[string][]string, at time.Time) {
	got := fleet.NoModels()
	o, _ := modelSetting(options)
	ids, masked := listed(o.Options, nil, 0)
	if len(ids) > 0 {
		readAt := at.UTC()
		names, makers := map[string]string{}, map[string]string{}
		modelNames(o.Options, names)
		if maker := profiles[d.profileName].maker; maker != nil {
			for _, id := range ids {
				makers[id] = maker(id)
			}
		}
		got = fleet.RuntimeModels{Source: fleet.ModelsFromRuntime, ReadAt: &readAt, IDs: ids, Efforts: efforts,
			Labels: names, Makers: makers}.Normalized()
	}
	if masked > 0 {
		d.logf("%s: %d model ids hold a value of the session's environment and are not listed", d.runtime, masked)
	}
	d.mu.Lock()
	d.models = got
	d.mu.Unlock()
	if err := d.modelStore.Save(modelsName, keptModels{Profile: d.profileName, Binary: d.binary, Models: got}); err != nil {
		d.logf("%s: the list of models could not be kept: %s", d.runtime, logtext.Text(bareCause(err), logMax))
	}
}

// probeSoon says that an agent has just started well, so a list that could not be
// read, or is old, may be read now.
func (d *Driver) probeSoon() {
	select {
	case d.probed <- struct{}{}:
	default:
	}
}

// probeModels reads the list after a start of the service, tries again until that
// works, and reads it anew once it is half a day old, or after a create or a resume
// once the read is old. A later read that fails keeps the list and is made again an
// hour later, or after the next create or resume.
func (d *Driver) probeModels() {
	defer d.wg.Done()
	var left, said string // a scratch session not confirmed stopped, the failure last logged
	var read time.Time    // when this run last read the list, zero before it has
	failed := 0
	for d.ctx.Err() == nil {
		options, efforts, err := d.probe(&left)
		if d.ctx.Err() != nil {
			return
		}
		if err == nil {
			// The clock is read once, and before the list is kept, so that a
			// reader that can see the list (a create that asks for a read, a test
			// that then moves the clock) can trust it is no older than at. Taken
			// after the keep, a clock moved in between dates the list a whole
			// interval late, and if the clock is not moved again the next read is
			// never due: the daily read stops happening.
			at := d.now().Round(0)
			// Only now, so that a list that is there says nothing is left of its read.
			d.keepModels(options, efforts, at)
			failed, said = 0, ""
			read = at
			if !d.nextRead(read) {
				return
			}
			continue
		}
		if why := err.Error(); why != said {
			said = why
			d.logf("%s: the list of models could not be read, and is tried again: %s", d.runtime, logtext.Text(why, logMax))
		}
		// A list that was read stands, so one that is only old is no reason to try
		// in a loop. A scratch session still to be stopped is.
		if !read.IsZero() && left == "" {
			if _, ok := d.limits.list.Await(d.ctx, d.now, d.now().Round(0).Add(d.limits.list.Retry), d.probed); !ok {
				return
			}
			continue
		}
		wait := d.limits.probe[min(failed, len(d.limits.probe)-1)]
		failed++
		select {
		case <-time.After(wait):
		case <-d.probed:
		case <-d.ctx.Done():
			return
		}
	}
}

// nextRead waits for the next read of a list read at read: the daily one, or an
// earlier one that a create or a resume asks for once the list is old. It reports
// false when the service stops first.
func (d *Driver) nextRead(read time.Time) bool {
	due := read.Add(d.limits.list.Every)
	for {
		woken, ok := d.limits.list.Await(d.ctx, d.now, due, d.probed)
		if !ok || !woken || d.now().Round(0).Sub(read) >= d.limits.probeAge {
			return ok
		}
	}
}

// probe reads what a scratch session offers, and removes the session. left is the
// key of one an earlier probe could not end: it is ended first, so there is never
// more than one. The error's text is the service's own.
func (d *Driver) probe(left *string) ([]configOption, map[string][]string, error) {
	failed := func(err error) ([]configOption, map[string][]string, error) { return nil, nil, err }
	if *left != "" {
		if err := d.tearDown(*left); err != nil {
			return failed(errors.New("the scratch session of an earlier read could not be confirmed stopped"))
		}
		*left = ""
	}
	if _, why, refused := d.RuntimeRefusal(d.ctx); refused {
		return failed(errors.New(why))
	}
	env, err := d.callerEnv(fleet.SessionSpec{})
	if err != nil {
		return failed(inOurWords(err))
	}
	s := newSession(randomHex(16), record{Version: recordVersion, StartedAt: d.now().UTC().Truncate(time.Millisecond),
		Mode: fleet.PermissionModeState(fleet.PermissionModeDefault)})
	s.rec.Cwd = filepath.Join(d.sessionDir(s.key), workName)
	// The record is written first: whatever is made after it can be found.
	if err := d.records.Save(s.key, s.rec); err != nil {
		return failed(errors.New("the scratch session's record could not be written"))
	}
	defer func() {
		s.unlink()
		if err := d.tearDown(s.key); err != nil {
			*left = s.key
			d.logf("%s: a scratch session could not be confirmed stopped: %s", d.runtime, logtext.Text(bareCause(err), logMax))
		}
	}()
	if err := privfs.MkdirAll(s.rec.Cwd); err != nil {
		return failed(errors.New("the scratch session's folder could not be made"))
	}
	o, err := d.openSession(d.ctx, s, admission{cwd: s.rec.Cwd, env: env, mode: string(s.rec.Mode)}, toolStart{}, "")
	if err != nil {
		return failed(err)
	}
	defer o.done()
	return o.options, d.effortLevels(o), nil
}

// mostRead bounds how many models a probe chooses to read their effort levels.
const mostRead = 256

// effortLevels reads, of a scratch session, the effort levels of each model the
// session offers. A model that could not be chosen, or that was not reached
// inside the start's bound, has no entry: its levels are not known. It is nil
// when no model read has a level.
func (d *Driver) effortLevels(o opened) map[string][]string {
	setting, found := modelSetting(o.options)
	if !found {
		return nil
	}
	ids, _ := listed(setting.Options, nil, 0)
	out, any := map[string][]string{}, false
	options := o.options
	for _, id := range ids[:min(len(ids), mostRead)] {
		got, err := setOption(o.ctx, o.link, o.id, options, setting.ID, id)
		var refused *rpcError
		if errors.As(err, &refused) {
			continue
		}
		if err != nil {
			break // the agent is gone, or the start's bound is spent
		}
		options = got
		levels := []string{}
		if effort, has := effortSetting(options); has {
			levels, _ = listed(effort.Options, levels, 0)
		}
		out[id], any = levels, any || len(levels) > 0
	}
	if !any {
		return nil
	}
	return out
}
