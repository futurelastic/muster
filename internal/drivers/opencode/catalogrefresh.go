package opencode

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/privfs"
)

// Keeping the model list less than a day old (muster #999).
//
// Reading the runtime again is not enough on its own, because what a server lists
// is decided by the catalog that server holds. Measured on 1.19.6 and 2.6.6
// (docs/adr/496):
//
//   - every server this driver starts has its own cache and data directory, so
//     the service user's own catalog file is read by none of them;
//   - a 1.x server builds its list ONCE: from the file in its cache directory, or,
//     with no file, from the list compiled into the binary. It fetches a newer
//     catalog into that file at start and every hour, and its list never changes;
//   - a 2.x server keeps the catalog in its database, fetches it on the first
//     request that needs it, stores it only when the fetch worked, and does pick
//     the new one up while running.
//
// So a refresh is a server of the service's own, started on an empty directory,
// read only once the runtime has shown it fetched a catalog: the models file on
// 1.x, the stored catalog row on 2.x. No evidence in time is a failed refresh,
// and the list held stays. No session is asked, restarted or prompted.
//
// On 1.x the fetched file is kept in the state directory and copied into the
// directory of every server started afterwards, so a create accepts what the
// list shows.

const (
	// catalogFetchWait bounds the wait for the runtime's own fetch. 1.19.6 gives
	// one request 10 s and makes up to three.
	catalogFetchWait = 45 * time.Second
	// catalogFetchPoll is how often that evidence is looked for.
	catalogFetchPoll = 200 * time.Millisecond
	// catalogSourceMax bounds a catalog file that is copied, and a database that
	// is searched. A real one is a few megabytes.
	catalogSourceMax = 64 << 20
)

// The two names with which an operator takes the catalog over (sessionEnv): a
// file of their own, or no fetching at all. The runtime then fetches nothing, so
// there is nothing to wait for.
const (
	modelsPathEnv         = "OPENCODE_MODELS_PATH"
	disableModelsFetchEnv = "OPENCODE_DISABLE_MODELS_FETCH"
)

// wire2CatalogRow is the key a 2.x server stores a fetched catalog under. It
// writes it after a fetch that worked and never for the list in the binary.
var wire2CatalogRow = regexp.MustCompile(`models-dev:v[0-9]+:catalog:`)

// catalogSourceIn is where the last fetched 1.x catalog files are kept.
func catalogSourceIn(stateDir string) string {
	return filepath.Join(stateBase(stateDir), "catalog-source")
}

// noCatalogSeed marks a start that must begin with no catalog: the server a
// refresh is made on, whose catalog file is the proof that it fetched one.
type noCatalogSeed struct{}

// startCatalogRefresh starts the reads of the catalog that keep the list current:
// one at start-up (muster #496) and then on the daily schedule (internal/refresh,
// muster #999). It runs only with a state directory — the same condition as the stored
// file, and as everything else the driver does at a start — and stops with
// Shutdown. In the background: a runtime that is slow to start must not hold the
// service's start, and the stored list is already being served meanwhile.
func (d *Driver) startCatalogRefresh() {
	if d.noCatalogRefresh || d.store == nil || d.shared != nil || d.refreshDone != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	d.refreshCancel = cancel
	d.refreshDone = make(chan struct{})
	d.refreshedOnce = make(chan struct{})
	done, first := d.refreshDone, d.refreshedOnce
	go func() {
		defer close(done)
		d.catalogSchedule.Run(ctx, d.now, func(startUp bool) bool {
			if startUp {
				defer close(first)
			}
			worked := false
			// muster #816: a panic costs this read; the list held goes on being served.
			d.contained("the refresh of the model catalog", func() { worked = d.refreshCatalog(ctx, startUp) })
			return worked
		})
	}()
}

// stopCatalogRefresh ends the refresh and waits for it, so the server it may have
// started is gone before Shutdown stops the others. Safe to call any number of times.
func (d *Driver) stopCatalogRefresh() {
	if d.refreshDone == nil {
		return
	}
	d.refreshCancel()
	<-d.refreshDone
}

// refreshCatalog replaces the list with what a freshly fetched catalog says, and
// reports whether it did. When it could not, the list held is kept, the failure
// is recorded with it and said once, and only a driver that holds no model at all
// reads whatever a server can tell it.
//
// startUp is the first read of a run: with nothing held, a relaunched session's
// server is asked before the driver's own, as before.
//
// The server started here has no session on it: no prompt is sent and nothing is
// spent. Sessions that are parked have no server to ask and are not started.
func (d *Driver) refreshCatalog(ctx context.Context, startUp bool) bool {
	spec := fleet.SessionSpec{Cwd: fleet.AbsolutePath(d.sessionRoot)}
	rctx, cancel := d.bounded(ctx)
	defer cancel()
	// The probe's working directory is the session root: a directory this driver
	// owns, holding nothing a project would configure. It is started as a create
	// with no agent and no model would be, so it has the credentials such a create
	// has and answers what such a create would be told.
	probe, err := d.startSessionServer(context.WithValue(rctx, noCatalogSeed{}, true), spec)
	if err != nil {
		err = fmt.Errorf("the runtime did not start: %w", err)
	} else {
		defer d.discardServer(probe)
		err = d.refreshFrom(ctx, probe, spec)
	}
	if ctx.Err() != nil {
		return false
	}
	if err == nil {
		if d.refreshFailing {
			d.say("opencode: the model catalog is being refreshed again")
		}
		d.refreshFailing = false
		return true
	}
	if !d.refreshFailing {
		d.say("opencode: the model catalog could not be refreshed (%v); a list already held is kept, and it is tried again every %s",
			err, d.catalogSchedule.Retry)
	}
	d.refreshFailing = true
	defer d.noteRefreshFailed()
	if d.holdsCatalogModels() {
		return false
	}
	// Nothing to keep: any list is better than none.
	if startUp && d.readRunning(ctx) {
		return false
	}
	if probe != nil && ctx.Err() == nil {
		d.readForRefresh(ctx, probe)
	}
	return false
}

// readRunning reads the list from a running session's server, and reports whether
// one answered. Those were relaunched a moment ago with this machine's
// credentials.
func (d *Driver) readRunning(ctx context.Context) bool {
	d.mu.RLock()
	var running []*server
	for _, k := range d.seen {
		if k.srv != nil && d.phaseOf(k.srv) == phaseRunning {
			running = append(running, k.srv)
		}
	}
	d.mu.RUnlock()
	for _, srv := range running {
		if ctx.Err() != nil {
			return false
		}
		if d.readForRefresh(ctx, srv) {
			return true
		}
	}
	return false
}

// refreshFrom waits for probe's runtime to have fetched a catalog, reads the list
// from it, keeps the fetched file, and records the list as refreshed now.
func (d *Driver) refreshFrom(ctx context.Context, probe *server, spec fleet.SessionSpec) error {
	// Bounded whole: a server that stops answering must not end the schedule.
	ctx, cancel := context.WithTimeout(ctx, d.catalogFetch+d.catalogSettle+d.deadline)
	defer cancel()
	env, err := d.sessionEnvFor(spec)
	if err != nil {
		return err
	}
	if !operatorOwnsCatalog(env) {
		if err := d.waitCatalogFetched(ctx, probe); err != nil {
			return err
		}
	}
	ans, read := d.settledCatalog(ctx, probe, nil)
	switch {
	case read == catalogUnknown:
		return errors.New("the runtime did not say what it lists")
	case read == catalogEmpty && d.holdsCatalogModels():
		// A refresh never empties a runtime that had a list; the create-time check,
		// which reads for itself, is what refuses a model that is gone.
		return errors.New("the runtime listed no model")
	}
	if probe.wire != wire2 {
		if err := d.keepCatalogSource(probe.dir); err != nil {
			d.say("opencode: the fetched model catalog could not be kept (%v); a session started now fetches its own", err)
		}
	}
	d.noteRefreshed(ans)
	return nil
}

// operatorOwnsCatalog reports whether a session with env is told to use a catalog
// of the operator's own: nothing is fetched for it, and none is copied to it.
func operatorOwnsCatalog(env map[string]string) bool {
	if env[envKey(modelsPathEnv)] != "" {
		return true
	}
	v := strings.ToLower(env[envKey(disableModelsFetchEnv)])
	return v == "1" || v == "true"
}

// waitCatalogFetched waits for the evidence that srv's runtime fetched a catalog.
// On 1.x nothing is asked of the server meanwhile: the first question about its
// models fixes the list it answers with for as long as it runs. On 2.x the first
// question is what makes it fetch, so one is asked.
func (d *Driver) waitCatalogFetched(ctx context.Context, srv *server) error {
	window := time.NewTimer(d.catalogFetch)
	defer window.Stop()
	tick := time.NewTicker(catalogFetchPoll)
	defer tick.Stop()
	asked := false
	for {
		if srv.wire == wire2 {
			if !asked {
				asked = true
				if _, _, err := d.fetchCatalog(ctx, srv); err != nil {
					return fmt.Errorf("the runtime stopped answering: %w", err)
				}
			}
			if wire2CatalogStored(srv.dir) {
				return nil
			}
		} else if len(catalogFiles(sessionCatalogDir(srv.dir))) > 0 {
			// The runtime renames the file into place and only then drops what it had
			// read before, so the first question waits one more beat.
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-tick.C:
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-window.C:
			return fmt.Errorf("the runtime fetched no model catalog within %s", d.catalogFetch)
		case <-tick.C:
		}
	}
}

// sessionCatalogDir is where a 1.x server in the scoped directory dir keeps its
// catalog file.
func sessionCatalogDir(dir string) string {
	return filepath.Join(scopedEnv(dir)["XDG_CACHE_HOME"], "opencode")
}

// catalogFiles names the catalog files in dir: models.json, or models-<hash>.json
// where the runtime was told another address to fetch from. Only regular files
// of a plausible size.
func catalogFiles(dir string) []string {
	matches, err := filepath.Glob(filepath.Join(dir, "models*.json"))
	if err != nil {
		return nil
	}
	var out []string
	for _, path := range matches {
		info, err := os.Lstat(path)
		if err == nil && info.Mode().IsRegular() && info.Size() > 0 && info.Size() <= catalogSourceMax {
			out = append(out, path)
		}
	}
	return out
}

// wire2CatalogStored reports whether the 2.x server in the scoped directory dir
// has stored a fetched catalog. Its database, and the log beside it that has not
// been folded in yet, are searched for the row's key.
func wire2CatalogStored(dir string) bool {
	data := filepath.Join(scopedEnv(dir)["XDG_DATA_HOME"], "opencode")
	for _, pattern := range []string{"*.db", "*.db-wal"} {
		matches, err := filepath.Glob(filepath.Join(data, pattern))
		if err != nil {
			continue
		}
		for _, path := range matches {
			raw, err := readBounded(path, catalogSourceMax)
			if err == nil && wire2CatalogRow.Match(raw) {
				return true
			}
		}
	}
	return false
}

// readBounded reads at most max bytes of the regular file at path.
func readBounded(path string, max int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", filepath.Base(path))
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > max {
		return nil, fmt.Errorf("%s is larger than %d bytes", filepath.Base(path), max)
	}
	return raw, nil
}

// copyCatalogFile puts the catalog file from at to, atomically and readable by
// the service user alone, keeping the time it was fetched: the runtime judges by
// that time whether to fetch again.
func copyCatalogFile(from, to string) error {
	info, err := os.Lstat(from)
	if err != nil {
		return err
	}
	raw, err := readBounded(from, catalogSourceMax)
	if err != nil {
		return err
	}
	tmp, err := privfs.CreateTemp(filepath.Dir(to), ".models-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_, err = tmp.Write(raw)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(name, 0o600)
	}
	if err == nil {
		err = os.Chtimes(name, info.ModTime(), info.ModTime())
	}
	if err == nil {
		err = os.Rename(name, to)
	}
	if err != nil {
		_ = os.Remove(name)
	}
	return err
}

// keepCatalogSource keeps the catalog files the refresh server in dir fetched,
// in place of any kept before.
func (d *Driver) keepCatalogSource(dir string) error {
	if d.catalogSource == "" || dir == "" {
		return nil
	}
	fetched := catalogFiles(sessionCatalogDir(dir))
	if len(fetched) == 0 {
		return nil // the operator's own catalog: nothing was fetched
	}
	if err := privfs.MkdirAll(d.catalogSource); err != nil {
		return err
	}
	kept := make(map[string]bool, len(fetched))
	for _, from := range fetched {
		name := filepath.Base(from)
		if err := copyCatalogFile(from, filepath.Join(d.catalogSource, name)); err != nil {
			return err
		}
		kept[name] = true
	}
	// A file fetched from an address that is no longer in use must not be handed on.
	for _, path := range catalogFiles(d.catalogSource) {
		if !kept[filepath.Base(path)] {
			if err := os.Remove(path); err != nil {
				return err
			}
		}
	}
	return nil
}

// seedCatalogSource copies the kept catalog into the scoped directory dir of a
// 1.x server about to start, so it lists what the last refresh listed, or
// something newer it fetches in time. A file there that is as new is left alone.
//
// A directory that held a session was writable by that session, so nothing is
// written where a link stands in the way.
func (d *Driver) seedCatalogSource(ctx context.Context, dir string) {
	if d.catalogSource == "" || ctx.Value(noCatalogSeed{}) != nil {
		return
	}
	kept := catalogFiles(d.catalogSource)
	if len(kept) == 0 {
		return
	}
	to := sessionCatalogDir(dir)
	if err := plainDirs(dir, to); err != nil {
		d.say("opencode: the model catalog was not copied for a session (%v); it fetches its own", err)
		return
	}
	for _, from := range kept {
		target := filepath.Join(to, filepath.Base(from))
		source, err := os.Lstat(from)
		if err != nil {
			continue
		}
		if have, err := os.Lstat(target); err == nil && have.Mode().IsRegular() && !have.ModTime().Before(source.ModTime()) {
			continue
		}
		if err := copyCatalogFile(from, target); err != nil {
			d.say("opencode: the model catalog was not copied for a session (%v); it fetches its own", err)
		}
	}
}

// plainDirs makes every directory from root down to dir that is missing, and
// refuses when one of them is something other than a directory: a link there
// would lead a write out of the session's own directory.
func plainDirs(root, dir string) error {
	rel, err := filepath.Rel(root, dir)
	if err != nil {
		return err
	}
	at := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		at = filepath.Join(at, part)
		info, err := os.Lstat(at)
		switch {
		case errors.Is(err, os.ErrNotExist):
			if err := privfs.MkdirAll(at); err != nil {
				return err
			}
		case err != nil:
			return err
		case !info.IsDir():
			return fmt.Errorf("%s in the session's directory is not a directory", part)
		}
	}
	return nil
}

// settledCatalog reads srv's catalog until two answers in a row agree or the
// settle window ends, and returns the last usable one. The first answer of a
// server that has only just started can be the list built into the binary (muster
// #384), so one answer is not trusted; a create, which needs no such care, has its
// own settle. each, when not nil, is given every usable answer as it arrives.
// catalogUnknown is a server that gave no usable answer at all.
func (d *Driver) settledCatalog(ctx context.Context, srv *server, each func(catalogAnswer, catalogRead)) (catalogAnswer, catalogRead) {
	window := time.NewTimer(d.catalogSettle)
	defer window.Stop()
	tick := time.NewTicker(d.catalogPoll)
	defer tick.Stop()
	var last catalogAnswer
	lastRead := catalogUnknown
	for {
		ans, read, err := d.fetchCatalog(ctx, srv)
		if err != nil {
			return last, lastRead
		}
		if read != catalogUnknown {
			if each != nil {
				each(ans, read)
			}
			agrees := lastRead != catalogUnknown && sameAnswer(last, ans)
			last, lastRead = ans, read
			if agrees {
				return last, lastRead
			}
		}
		select {
		case <-ctx.Done():
			return last, lastRead
		case <-window.C:
			return last, lastRead
		case <-tick.C:
		}
	}
}

// readForRefresh reads srv's catalog with no proof that it is a fresh one, and
// records what it learned. It reports whether the server gave an answer at all,
// which is what decides whether another server is worth asking.
//
// What such a read records is narrower than what a create's does: an answer that
// lists models is the latest read, but an answer that lists NONE replaces nothing
// that lists some. A restart never empties a runtime that had a list; the
// create-time check, which reads for itself, is what refuses a model the runtime
// no longer has.
func (d *Driver) readForRefresh(ctx context.Context, srv *server) bool {
	ctx, cancel := d.bounded(ctx)
	defer cancel()
	_, read := d.settledCatalog(ctx, srv, func(ans catalogAnswer, read catalogRead) {
		if read == catalogListed || !d.holdsCatalogModels() {
			d.noteCatalog(ans)
		}
	})
	return read != catalogUnknown
}
