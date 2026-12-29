package opencode

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/futurelastic/muster/internal/privfs"
)

// The catalog that outlives a restart (muster #496).
//
// GET /v1/runtimes lists the models a create on this machine would accept, from
// the last catalog read (catalog.go, muster #400). That read lived only in memory,
// so every restart — every update — put the row back at `none` until somebody
// created a session through the API, and a client that offers no picker for a
// runtime with no list had no way to make that create happen.
//
// Two things close it, and neither makes the list less honest:
//
//   - Every usable read is kept in the state directory, and read again at start-up.
//     It is served as the same source it was (`runtime`, with its own readAt) plus a
//     marker that says it was read by an earlier run (`stored`), until a fresh read
//     replaces it. A source of its own would read as `none` to every client that
//     predates it, which is the bug.
//   - The service reads the catalog itself once it is up, and again at least every
//     half day, from one short-lived server of its own that answers nothing and is
//     gone as soon as it has been asked (catalogrefresh.go, muster #999).
//
// The file holds only ids, the runtime's own default per provider, the
// per-model effort values, input modalities, context sizes and display names,
// and a time: no credential, no path, no session. The provider policy is applied when the list
// is built (Models), never when the file is written, so a policy narrowed across
// the restart narrows what the stored list says.

// catalogRecordVersion is the format of the stored catalog; a file with another is
// not understood and reads as no catalog, never as an error.
const catalogRecordVersion = 1

// catalogFileMax bounds what a stored catalog may be before it is not read at all.
// A real one is some tens of kilobytes.
const catalogFileMax = 4 << 20

// catalogRecord is the stored catalog. It is catalogAnswer plus when it was read.
type catalogRecord struct {
	Version  int                 `json:"version"`
	ReadAtMs int64               `json:"readAtMs"`
	IDs      []string            `json:"ids"`
	Defaults map[string]string   `json:"defaults,omitempty"`
	Efforts  map[string][]string `json:"efforts,omitempty"`
	Input    map[string][]string `json:"input,omitempty"`
	Context  map[string]int      `json:"context,omitempty"`
	// Names is absent in a file written before muster #997, which still loads.
	Names map[string]string `json:"names,omitempty"`
	// FetchedAtMs is when the runtime last fetched a catalog this list comes
	// from, and RefreshFailedAtMs the latest refresh that failed since (muster
	// #999). Both are absent in an older file, and when there was none.
	FetchedAtMs       int64 `json:"fetchedAtMs,omitempty"`
	RefreshFailedAtMs int64 `json:"refreshFailedAtMs,omitempty"`
}

// stateBase is the directory a state directory keeps everything of this driver's in.
func stateBase(stateDir string) string { return filepath.Join(stateDir, "opencode") }

// catalogFileIn is where the stored catalog lives. Beside the session records and
// the session directories, in neither of them: the sweeps of those two read every
// entry as a session's, and this is nobody's.
func catalogFileIn(stateDir string) string {
	return filepath.Join(stateBase(stateDir), "catalog.json")
}

// readCatalogFile reads the stored catalog. A file that is not there is nil with no
// error (nothing has been stored yet); one that is there and cannot be used — not
// readable, not JSON, another version, ids that are not "provider/model" — is nil
// with the reason, which the caller logs and then proceeds as if nothing were
// stored. The reads of the runtime that follow replace it.
func readCatalogFile(path string) (*catalogSnapshot, error) {
	f, err := openCatalogFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, catalogFileMax+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > catalogFileMax {
		return nil, fmt.Errorf("larger than %d bytes", catalogFileMax)
	}
	var rec catalogRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, fmt.Errorf("not a stored catalog: %w", err)
	}
	if rec.Version != catalogRecordVersion {
		return nil, fmt.Errorf("version %d is not one this build reads", rec.Version)
	}
	if rec.ReadAtMs <= 0 {
		return nil, errors.New("it names no time it was read")
	}
	seen := make(map[string]bool, len(rec.IDs))
	ids := make(modelCatalog, 0, len(rec.IDs))
	for _, id := range rec.IDs {
		provider, model, ok := strings.Cut(id, "/")
		if !ok || provider == "" || model == "" {
			return nil, fmt.Errorf("%q is not a provider/model id", id)
		}
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	defaults := make(map[string]string, len(rec.Defaults))
	for p, m := range rec.Defaults {
		defaults[p] = m
	}
	// Efforts are kept only for ids the file actually lists, so a stray key
	// cannot name an effort for a model a create would refuse anyway. A key
	// present with an empty slice stays present: it is the model that takes none.
	var efforts map[string][]string
	if len(rec.Efforts) > 0 {
		efforts = make(map[string][]string, len(rec.Efforts))
		for id, vals := range rec.Efforts {
			if !seen[id] {
				continue
			}
			// An earlier build wrote an empty list as null; it is read back as
			// the empty list it stands for (muster #1000).
			efforts[id] = copyList(vals)
		}
	}
	// Input modalities and context sizes are kept, like efforts, only for ids
	// the file actually lists. An empty modality list or a non-positive size is
	// dropped: it is not a value the runtime would have named, so keeping it
	// would be a stored guess (muster #665).
	var inputs map[string][]string
	if len(rec.Input) > 0 {
		inputs = make(map[string][]string, len(rec.Input))
		for id, vals := range rec.Input {
			if !seen[id] || len(vals) == 0 {
				continue
			}
			inputs[id] = append([]string(nil), vals...)
		}
		if len(inputs) == 0 {
			inputs = nil
		}
	}
	var contexts map[string]int
	if len(rec.Context) > 0 {
		contexts = make(map[string]int, len(rec.Context))
		for id, n := range rec.Context {
			if !seen[id] || n <= 0 {
				continue
			}
			contexts[id] = n
		}
		if len(contexts) == 0 {
			contexts = nil
		}
	}
	var names map[string]string
	for id, name := range rec.Names {
		if seen[id] && name != "" {
			if names == nil {
				names = make(map[string]string, len(rec.Names))
			}
			names[id] = name
		}
	}
	return &catalogSnapshot{
		answer:    catalogAnswer{ids: ids, defaults: defaults, efforts: efforts, inputs: inputs, contexts: contexts, names: names},
		readAt:    time.UnixMilli(rec.ReadAtMs).UTC(),
		stored:    true,
		fetchedAt: fromMillis(rec.FetchedAtMs),
		failedAt:  fromMillis(rec.RefreshFailedAtMs),
	}, nil
}

// writeCatalogFile stores snap atomically, readable by the service user alone.
func writeCatalogFile(path string, snap *catalogSnapshot) error {
	rec := catalogRecord{
		Version:           catalogRecordVersion,
		ReadAtMs:          snap.readAt.UnixMilli(),
		IDs:               append([]string{}, snap.answer.ids...),
		Defaults:          snap.answer.defaults,
		Efforts:           snap.answer.efforts,
		Input:             snap.answer.inputs,
		Context:           snap.answer.contexts,
		Names:             snap.answer.names,
		FetchedAtMs:       toMillis(snap.fetchedAt),
		RefreshFailedAtMs: toMillis(snap.failedAt),
	}
	raw, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := privfs.MkdirAll(dir); err != nil {
		return err
	}
	tmp, err := privfs.CreateTemp(dir, ".catalog-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_, werr := tmp.Write(raw)
	cerr := tmp.Close()
	if werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Chmod(name, 0o600)
	}
	if werr == nil {
		werr = replaceCatalogFile(name, path)
	}
	if werr != nil {
		_ = os.Remove(name)
		return werr
	}
	return nil
}

// toMillis and fromMillis keep "never" as zero in the stored file.
func toMillis(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func fromMillis(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

// CatalogAge says how old the stored model list is (muster #999). A zero time is
// one the file does not name.
type CatalogAge struct {
	// ReadAt is when a server last answered with the list.
	ReadAt time.Time
	// FetchedAt is when the runtime last fetched the catalog the list comes from.
	FetchedAt time.Time
	// FailedAt is the latest refresh that failed since FetchedAt.
	FailedAt time.Time
}

// ReadCatalogAge reads the age of the list stored under stateDir. Nil with no
// error: nothing is stored yet.
func ReadCatalogAge(stateDir string) (*CatalogAge, error) {
	snap, err := readCatalogFile(catalogFileIn(stateDir))
	if err != nil || snap == nil {
		return nil, err
	}
	return &CatalogAge{ReadAt: snap.readAt, FetchedAt: snap.fetchedAt, FailedAt: snap.failedAt}, nil
}

// loadStoredCatalog makes the catalog an earlier run stored this driver's last
// read, marked stored, before anything is resumed. Without a state directory there
// is nothing to read. A file that cannot be used is said once and then ignored.
func (d *Driver) loadStoredCatalog() {
	if d.catalogFile == "" {
		return
	}
	snap, err := readCatalogFile(d.catalogFile)
	if err != nil {
		d.say("opencode: the stored model catalog could not be used (%v); the list is read again from the runtime", err)
		return
	}
	if snap == nil {
		return
	}
	d.catMu.Lock()
	defer d.catMu.Unlock()
	if d.lastCatalog == nil {
		d.lastCatalog = snap
	}
}

// persistCatalog stores snap, with d.catMu held so the file always says what the
// memory says. A write that fails costs the next restart its list, never the read
// that was made: it is said when it starts failing and when it stops.
func (d *Driver) persistCatalog(snap *catalogSnapshot) {
	if d.catalogFile == "" {
		return
	}
	err := writeCatalogFile(d.catalogFile, snap)
	switch {
	case err != nil && !d.catalogWriteFailed:
		d.say("opencode: could not store the model catalog (%v); a restart will not have it until it is stored", err)
	case err == nil && d.catalogWriteFailed:
		d.say("opencode: the model catalog is being stored again")
	}
	d.catalogWriteFailed = err != nil
}

// holdsCatalogModels reports whether the last read, stored or fresh, lists a model.
func (d *Driver) holdsCatalogModels() bool {
	d.catMu.Lock()
	defer d.catMu.Unlock()
	return d.lastCatalog != nil && len(d.lastCatalog.answer.ids) > 0
}

// sameAnswer reports whether two answers list the same ids, defaults, effort
// values, input modalities, context sizes and display names.
func sameAnswer(a, b catalogAnswer) bool {
	if len(a.ids) != len(b.ids) || len(a.defaults) != len(b.defaults) || len(a.efforts) != len(b.efforts) ||
		len(a.inputs) != len(b.inputs) || len(a.contexts) != len(b.contexts) {
		return false
	}
	if !maps.Equal(a.names, b.names) {
		return false
	}
	for i := range a.ids {
		if a.ids[i] != b.ids[i] {
			return false
		}
	}
	for p, m := range a.defaults {
		if b.defaults[p] != m {
			return false
		}
	}
	for id, vals := range a.efforts {
		other, ok := b.efforts[id]
		if !ok || len(vals) != len(other) {
			return false
		}
		for i := range vals {
			if vals[i] != other[i] {
				return false
			}
		}
	}
	for id, vals := range a.inputs {
		other, ok := b.inputs[id]
		if !ok || len(vals) != len(other) {
			return false
		}
		for i := range vals {
			if vals[i] != other[i] {
				return false
			}
		}
	}
	for id, n := range a.contexts {
		if b.contexts[id] != n {
			return false
		}
	}
	return true
}
