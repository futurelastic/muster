package opencode

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"sort"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/grant"
)

// wireProviders is the subset of the runtime's GET /config/providers this
// driver reads: each provider that is usable on this server, and the model ids
// it offers. A provider with no credential here is not listed, which is the
// point — the catalog answers "what would a first turn accept", not "what does
// the vendor sell".
type wireProviders struct {
	Providers []struct {
		ID     string                    `json:"id"`
		Models map[string]wireModelEntry `json:"models"`
	} `json:"providers"`
	// Default is the runtime's own pick per provider: provider id to model id.
	// The runtime sends it as an empty object when it has none to name.
	Default map[string]string `json:"default"`
}

// wireModelEntry is the subset of a listed model this driver reads: its
// reasoning-effort variants, whose keys are the effort values the model accepts
// (muster #657), its capabilities (muster #665), and its token limit. The
// variant configs themselves are not read — the create carries the effort as the
// model's `variant` and the runtime decides. A model with no variants takes none.
type wireModelEntry struct {
	// Name is the model's display name (muster #997). Read as raw JSON, so a
	// value that is not a string costs that one name and not the whole read.
	Name     json.RawMessage            `json:"name"`
	Variants map[string]json.RawMessage `json:"variants"`
	// Capabilities is the runtime's capability object. Only its `input` object
	// — a map of modality names to booleans, e.g.
	// {"text":true,"image":true,"audio":false} — is read (muster #665): the names
	// set true are the input kinds the model takes. An absent object, or one
	// naming nothing true, is "the runtime named no input modalities for this
	// model", never "takes no input".
	Capabilities map[string]json.RawMessage `json:"capabilities"`
	// Limit is the runtime's token-limit object. `input` — the largest input, in
	// tokens — is read first, then `context` (muster #665); the first positive
	// one is the size. An absent object, or neither key positive, is "the
	// runtime named no size".
	Limit map[string]json.RawMessage `json:"limit"`
}

// effortValues returns the effort values a model's variants name, sorted, or an
// empty (non-nil) slice for one that names none.
func effortValues(variants map[string]json.RawMessage) []string {
	out := make([]string, 0, len(variants))
	for name := range variants {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// inputModalityOrder is the order input modalities are reported in (muster
// #665). The runtime sends them as a JSON object of booleans, whose key order
// Go does not preserve, so the driver imposes one: the kinds common to every
// model first, then any other kind the runtime named true, sorted. A fixed
// order keeps the list stable across reads and between the service and a peer.
var inputModalityOrder = []string{"text", "image", "audio", "video", "pdf"}

// inputModalities returns the input modalities a model takes, in a fixed order,
// or nil when the runtime named none (muster #665). The runtime reports them
// under the model's `capabilities` as an object of booleans
// ({"input":{"text":true,"image":true,"audio":false,...}}); the driver lists the
// kinds set true. An absent object, or one naming nothing true, is not a value a
// runtime would mean — every model takes at least text — so it is read as "not
// reported", never as "takes no input".
func inputModalities(caps map[string]json.RawMessage) []string {
	raw, ok := caps["input"]
	if !ok || len(raw) == 0 {
		return nil
	}
	var flags map[string]bool
	if err := json.Unmarshal(raw, &flags); err != nil {
		return nil
	}
	out := make([]string, 0, len(flags))
	seen := make(map[string]bool, len(flags))
	for _, name := range inputModalityOrder {
		if flags[name] {
			out = append(out, name)
			seen[name] = true
		}
	}
	var rest []string
	for name, on := range flags {
		if on && !seen[name] {
			rest = append(rest, name)
		}
	}
	sort.Strings(rest)
	out = append(out, rest...)
	if len(out) == 0 {
		return nil
	}
	return out
}

// modelContext returns the largest input a model takes, in tokens, when the
// runtime reports a positive one (muster #665). `limit.input` is preferred: it
// is the model's own input budget, where `limit.context` is the whole window
// shared by input and output, so where both are present `input` is the honest
// figure. A value that is absent, not a number, or not positive is "not
// reported": a max input of zero or less is not something a runtime would mean,
// and reading it as a size would be a guess.
func modelContext(limit map[string]json.RawMessage) (int, bool) {
	if n, ok := positiveTokens(limit["input"]); ok {
		return n, true
	}
	return positiveTokens(limit["context"])
}

// positiveTokens decodes raw as a token count, reporting false unless it is
// present, a number, and positive.
func positiveTokens(raw json.RawMessage) (int, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	var n int
	if err := json.Unmarshal(raw, &n); err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// catalogAnswer is what one usable read of the runtime's catalog carried: every
// "provider/model" id it listed, before any policy, the runtime's own default
// model per provider, the reasoning-effort values each listed model takes, its
// input modalities, and the largest input it takes.
type catalogAnswer struct {
	ids      modelCatalog
	defaults map[string]string
	// efforts maps a "provider/model" id to the effort values that model
	// accepts (muster #657). A key present with an empty slice means the model
	// was listed and names no effort, so it takes none. A key absent means this
	// read carried no effort names for that model — a 2.x read (the variant
	// shape was not measured; docs/adr/575), or a 1.x read whose body this
	// driver could not parse down to it. A create treats absence as "could not
	// tell" and carries the effort rather than refuse it (§5.7); a list absent
	// in whole is nil, which is what a 2.x read always is.
	efforts map[string][]string
	// inputs maps a "provider/model" id to the input modalities the runtime
	// named for it, in a fixed order the driver imposes (muster #665; see
	// inputModalityOrder). A key present means the runtime named this model's
	// modalities; a key absent means this read carried none for it — a 2.x read
	// (ADR 575 measured no per-model metadata on 2.x; muster #710), or a model
	// the runtime described without modalities. A client reads a key absent as
	// "not known", never as "takes no image". A map absent in whole is nil,
	// which is what a 2.x read is.
	inputs map[string][]string
	// contexts maps a "provider/model" id to the largest input the runtime named
	// for it, in tokens (muster #665) — its `limit.input` where that is positive,
	// else `limit.context`. A key present means the runtime named a positive
	// size; a key absent means it named none, which a client must read as "not
	// known", never as "unbounded" or "zero". A map absent in whole is nil, which
	// is what a 2.x read is.
	contexts map[string]int
	// names maps a "provider/model" id to the display name the runtime's
	// provider catalogue gives it (muster #997). A key absent means it gave
	// none. Who made a model is not held: the id says it (Models).
	names map[string]string
}

// catalogSnapshot is the last usable answer this driver read, and when
// (muster #400). It is where GET /v1/runtimes gets the model list from: the
// driver makes no request of its own to build it, so there is one read of the
// catalog and one filter over it, and the list cannot disagree with what a
// create accepts.
//
// stored is true for the snapshot an earlier run of the service kept and this one
// loaded at start-up (muster #496; catalogstore.go). It is never true of a read
// this process made, so the first fresh read replaces it and takes the marker off.
type catalogSnapshot struct {
	answer catalogAnswer
	readAt time.Time
	stored bool
	// fetchedAt is when the runtime fetched the catalog the list was last
	// refreshed from, and failedAt the latest refresh that failed since (muster
	// #999; catalogrefresh.go). Zero when there was none.
	fetchedAt time.Time
	failedAt  time.Time
}

// behind reports whether a is an older view than held: it lists a provider held
// lists and leaves out a model held has for it.
func (a catalogAnswer) behind(held catalogAnswer) bool {
	listed := make(map[string]bool, len(a.ids))
	providers := map[string]bool{}
	for _, id := range a.ids {
		listed[id] = true
		providers[providerOfModel(id)] = true
	}
	for _, id := range held.ids {
		if providers[providerOfModel(id)] && !listed[id] {
			return true
		}
	}
	return false
}

// modelCatalog is the runtime's answer flattened to "provider/model" ids, the
// spelling SessionSpec.Model uses.
type modelCatalog []string

// has reports whether id is one of the catalog's entries, exactly. The runtime
// is case-sensitive about its ids and so is this.
func (c modelCatalog) has(id string) bool {
	for _, have := range c {
		if have == id {
			return true
		}
	}
	return false
}

// union returns the entries of both, each once, sorted.
func (c modelCatalog) union(other modelCatalog) modelCatalog {
	out := append(modelCatalog(nil), c...)
	for _, id := range other {
		if !out.has(id) {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// closest returns up to n catalog ids nearest to want, nearest first, and none
// when nothing is near enough to be a plausible misspelling — a wrong
// suggestion is worse than none.
func (c modelCatalog) closest(want string, n int) []string {
	type scored struct {
		id   string
		dist int
	}
	norm := normalizeModelID(want)
	limit := len(norm)/3 + 1
	var near []scored
	for _, have := range c {
		d := editDistance(norm, normalizeModelID(have))
		if d <= limit {
			near = append(near, scored{have, d})
		}
	}
	sort.SliceStable(near, func(i, j int) bool {
		if near[i].dist != near[j].dist {
			return near[i].dist < near[j].dist
		}
		return near[i].id < near[j].id
	})
	if len(near) > n {
		near = near[:n]
	}
	out := make([]string, len(near))
	for i, s := range near {
		out[i] = s.id
	}
	return out
}

// normalizeModelID folds the differences between spellings of one model that
// runtimes disagree on: case, and which of "-", "." and "_" separates a
// version.
func normalizeModelID(s string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case '.', '_':
			return '-'
		}
		return r
	}, strings.ToLower(s))
}

// editDistance is the Levenshtein distance between two strings, over bytes.
func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}

// catalogRead is what asking the runtime for its catalog came to.
type catalogRead int

const (
	// catalogUnknown: the runtime gave no usable answer — the endpoint is absent
	// (an older runtime), it answered an error, or its body is not the shape
	// this driver reads. That is "this driver could not tell", never "none".
	catalogUnknown catalogRead = iota
	// catalogListed: at least one model was listed.
	catalogListed
	// catalogEmpty: the runtime answered, in the shape this driver reads, and
	// listed no provider with a model. No provider is usable on this server.
	catalogEmpty
)

// readCatalog asks the session's own server which models it would accept.
//
// The answer keeps "could not tell" (catalogUnknown) apart from "listed
// nothing" (catalogEmpty), which the first version of this check folded
// together. Unknown proceeds exactly as it did before the check existed (§5.7:
// absence of evidence is not evidence of absence). Empty is a positive answer —
// the runtime says no provider here has a usable model — and muster #293 refuses
// a create on it: a session started there can only fall back to something the
// operator did not choose. "Listed nothing" requires the answer to carry the
// providers list, so a body of some other shape is still unknown.
//
// A server that does not answer at all is an error, because the create would
// fail on it anyway.
func (d *Driver) readCatalog(ctx context.Context, srv *server) (ans catalogAnswer, read catalogRead, err error) {
	ans, read, err = d.fetchCatalog(ctx, srv)
	if read != catalogUnknown {
		// Every usable answer is the freshest the machine has, so it is what the
		// runtime list reports (muster #400) — including each re-read in the
		// settle window below, which is why the snapshot is the latest answer and
		// never the union of several.
		d.noteCatalog(ans)
	}
	return ans, read, err
}

// fetchCatalog is the one request for the runtime's catalog and what it came to,
// without recording it: readCatalog records every usable answer, and the start-up
// read (catalogstore.go) records the ones it chooses to.
func (d *Driver) fetchCatalog(ctx context.Context, srv *server) (ans catalogAnswer, read catalogRead, err error) {
	// muster #701: 2.x has no route that lists a provider the configuration
	// defines, so the catalog is not a route swap — it is read from three
	// sources (the configuration document, and the provider and model routes)
	// and merged. See fetchCatalogWire2 and docs/adr/575.
	if srv.wire == wire2 {
		return d.fetchCatalogWire2(ctx, srv)
	}
	var wire wireProviders
	if err := d.do(ctx, srv, "GET", "/config/providers", nil, &wire); err != nil {
		if isUnreachable(err) {
			return catalogAnswer{}, catalogUnknown, err
		}
		return catalogAnswer{}, catalogUnknown, nil
	}
	if wire.Providers == nil {
		return catalogAnswer{}, catalogUnknown, nil
	}
	ans.efforts = map[string][]string{}
	ans.inputs = map[string][]string{}
	ans.contexts = map[string]int{}
	ans.names = map[string]string{}
	for _, p := range wire.Providers {
		for id, entry := range p.Models {
			full := p.ID + "/" + id
			ans.ids = append(ans.ids, full)
			// Present even when empty: the runtime listed this model and named
			// these effort values (none), which is a positive answer.
			ans.efforts[full] = effortValues(entry.Variants)
			// Input and context are present only where the runtime named them:
			// an absent key is "nothing named for this model", which a client
			// reads as "not known" rather than "takes no image"/"no limit"
			// (muster #665).
			if mods := inputModalities(entry.Capabilities); len(mods) > 0 {
				ans.inputs[full] = mods
			}
			if n, ok := modelContext(entry.Limit); ok {
				ans.contexts[full] = n
			}
			if name, ok := wire2String(entry.Name); ok && name != "" {
				ans.names[full] = name
			}
		}
	}
	sort.Strings(ans.ids)
	ans.defaults = wire.Default
	if len(ans.ids) == 0 {
		return ans, catalogEmpty, nil
	}
	return ans, catalogListed, nil
}

// noteCatalog records ans as the latest usable answer, and keeps it in the state
// directory so a restart still has it (muster #496).
//
// One answer is not recorded: one that is behind a list the service refreshed
// (muster #999). A server that has only just started can answer with the list
// compiled into the binary, and that must not put a day's models back a month.
func (d *Driver) noteCatalog(ans catalogAnswer) {
	snap := d.snapshotOf(ans)
	d.catMu.Lock()
	defer d.catMu.Unlock()
	if held := d.lastCatalog; held != nil {
		// A stored read is replaced by any fresh one: its time is another run's
		// clock, and one that is ahead of this one must not hold the list for ever.
		if !held.stored && snap.readAt.Before(held.readAt) {
			return
		}
		if !held.fetchedAt.IsZero() && ans.behind(held.answer) {
			return
		}
		snap.fetchedAt, snap.failedAt = held.fetchedAt, held.failedAt
	}
	d.lastCatalog = snap
	d.persistCatalog(snap)
}

// noteRefreshed records ans as what a catalog fetched just now lists: it
// replaces whatever is held (muster #999).
func (d *Driver) noteRefreshed(ans catalogAnswer) {
	snap := d.snapshotOf(ans)
	snap.fetchedAt = snap.readAt
	d.catMu.Lock()
	defer d.catMu.Unlock()
	d.lastCatalog = snap
	d.persistCatalog(snap)
}

// noteRefreshFailed records with the list held that the latest refresh failed, so
// the doctor can say why a list is old (muster #999). The list itself is kept.
func (d *Driver) noteRefreshFailed() {
	d.catMu.Lock()
	defer d.catMu.Unlock()
	if d.lastCatalog == nil {
		return
	}
	snap := *d.lastCatalog
	snap.failedAt = d.now().UTC()
	d.lastCatalog = &snap
	d.persistCatalog(&snap)
}

// snapshotOf is a copy of ans, read now.
func (d *Driver) snapshotOf(ans catalogAnswer) *catalogSnapshot {
	snap := &catalogSnapshot{answer: catalogAnswer{
		ids:      append(modelCatalog(nil), ans.ids...),
		defaults: make(map[string]string, len(ans.defaults)),
	}, readAt: d.now().UTC()}
	for p, m := range ans.defaults {
		snap.answer.defaults[p] = m
	}
	if ans.efforts != nil {
		snap.answer.efforts = make(map[string][]string, len(ans.efforts))
		for id, vals := range ans.efforts {
			snap.answer.efforts[id] = copyList(vals)
		}
	}
	if ans.inputs != nil {
		snap.answer.inputs = make(map[string][]string, len(ans.inputs))
		for id, vals := range ans.inputs {
			snap.answer.inputs[id] = copyList(vals)
		}
	}
	if ans.contexts != nil {
		snap.answer.contexts = make(map[string]int, len(ans.contexts))
		for id, n := range ans.contexts {
			snap.answer.contexts[id] = n
		}
	}
	snap.answer.names = maps.Clone(ans.names)
	return snap
}

// copyList is a copy of a per-model list that is never nil (muster #1000). An entry
// that is present and empty says the model takes nothing of the kind, and a nil
// slice would be encoded as null where the API promises an empty list.
func copyList(vals []string) []string { return append([]string{}, vals...) }

// Models is the list GET /v1/runtimes reports for this runtime (muster #400):
// the ids a create on this machine would accept, from the last catalog read.
// Before anything has read one — no create yet, and nothing stored by an earlier
// run — there is nothing to report, and that is "none", not an empty list the
// runtime vouched for. A list an earlier run stored is reported as what it was
// (source "runtime", its own readAt) with stored set, until a read replaces it
// (muster #496).
//
// It is built by within, the same filter checkProviders and settleModel use, so
// the list is exactly the catalog entries the operator's provider policy leaves
// usable. It makes no request.
func (d *Driver) Models() fleet.RuntimeModels {
	d.catMu.Lock()
	snap := d.lastCatalog
	d.catMu.Unlock()
	if snap == nil {
		return fleet.NoModels()
	}
	ids := snap.answer.ids.within(d.providers)
	readAt := snap.readAt
	m := fleet.RuntimeModels{
		Source: fleet.ModelsFromRuntime,
		ReadAt: &readAt,
		Stored: snap.stored,
		IDs:    []string(ids),
	}
	// The effort values ride the same policy filter as the ids, so the two
	// cannot disagree: a model the policy drops contributes no effort either.
	if snap.answer.efforts != nil {
		efforts := map[string][]string{}
		for _, id := range ids {
			if vals, ok := snap.answer.efforts[id]; ok {
				efforts[id] = copyList(vals)
			}
		}
		if len(efforts) > 0 {
			m.Efforts = efforts
		}
	}
	// Input modalities and context sizes ride the same policy filter as the ids,
	// so a client cannot be told about a model the policy drops: a key is
	// reported only for a model that is in the list (muster #665). A map with no
	// usable key at all is left nil, so the wire omits it.
	if snap.answer.inputs != nil {
		inputs := map[string][]string{}
		for _, id := range ids {
			if vals, ok := snap.answer.inputs[id]; ok {
				inputs[id] = copyList(vals)
			}
		}
		if len(inputs) > 0 {
			m.Input = inputs
		}
	}
	if snap.answer.contexts != nil {
		contexts := map[string]int{}
		for _, id := range ids {
			if n, ok := snap.answer.contexts[id]; ok {
				contexts[id] = n
			}
		}
		if len(contexts) > 0 {
			m.Context = contexts
		}
	}
	// Names ride the policy filter too: Normalized keeps one only for a listed id.
	m.Labels = snap.answer.names
	m.Makers = make(map[string]string, len(ids))
	for _, id := range ids {
		m.Makers[id] = driver.ProviderModelMaker(id)
	}
	if def := snap.answer.soleDefault(ids); def != "" {
		m.Default = &def
	}
	return m.Normalized()
}

var _ driver.ModelsReporter = (*Driver)(nil)

// soleDefault is the model the runtime would use for a create that names none,
// when this answer says so with certainty: exactly one provider lists models,
// the answer names a default for it, and that model is among usable. With
// several providers the runtime's pick depends on an order this driver has no
// way to see, and a guess is worse than null.
func (a catalogAnswer) soleDefault(usable modelCatalog) string {
	providers := map[string]bool{}
	for _, id := range a.ids {
		providers[providerOfModel(id)] = true
	}
	if len(providers) != 1 {
		return ""
	}
	for p := range providers {
		def, ok := a.defaults[p]
		if !ok || def == "" {
			return ""
		}
		if id := p + "/" + def; usable.has(id) {
			return id
		}
	}
	return ""
}

// within returns the entries the policy permits: those whose provider it allows
// and, where it names models, whose model it allows and no deny matches. It is
// the one place "is this id usable on this machine" is decided: checkProviders
// and settleModel use it to accept a create, and Models uses it to list what a
// create would accept (muster #400), so the two cannot drift.
func (c modelCatalog) within(p providerPolicy) modelCatalog {
	var out modelCatalog
	for _, id := range c {
		if p.permitsModel(id) {
			out = append(out, id)
		}
	}
	return out
}

// checkProviders refuses a create the provider policy leaves nothing to run on,
// and one whose model the runtime does not list. Called with the session's own
// server up and before any session exists on it. The catalog is read from the
// runtime on every create, never compiled in: catalogs change with runtime
// releases and with the credentials a session was given.
//
// model may be empty: the session then runs on whatever the runtime picks from
// what is usable, which is exactly why "nothing usable" has to be a refusal.
//
// A model the first answer does not list is not refused on that answer alone
// (muster #384). A freshly started server answers with the model list built
// into the binary until it has downloaded a newer one, and the two lists can
// disagree about a provider so that no id is in both; a refusal on the first
// answer would then refuse whatever an operator configured, some of the time.
// So the list is read again, for up to catalogSettle, and the model is accepted
// if any answer lists it. Only an id that no answer in the window listed is
// refused, with the nearest ids from every answer it saw — each of which this
// check would accept.
//
// It also reports whether the effort was checked against the model's listed
// values, which the session keeps to resolve the effort pin (muster #657).
func (d *Driver) checkProviders(ctx context.Context, srv *server, model, effort string, cwd fleet.AbsolutePath) (bool, error) {
	answer, read, err := d.readCatalog(ctx, srv)
	if err != nil {
		return false, err
	}
	cat := answer.ids
	switch read {
	case catalogUnknown:
		// "Could not tell" proceeds as it always did, except where the policy
		// judges single models and no model was pinned: then the runtime's
		// default must be known to be allowed, and it was not learned.
		if model == "" {
			return false, d.checkUnpinnedDefault(ctx, srv, cwd, answer, read)
		}
		// Nothing was learned of the catalog, so nothing is known of the effort
		// either: the create carries it and the pin is reported unresolved.
		return false, nil
	case catalogEmpty:
		return false, d.noUsableProvider(nil)
	}
	usable := cat.within(d.providers)
	if len(usable) == 0 {
		return false, d.noUsableProvider(cat)
	}
	if model == "" {
		return false, d.checkUnpinnedDefault(ctx, srv, cwd, answer, read)
	}
	if usable.has(model) {
		return d.checkEffort(model, effort, answer.efforts)
	}
	seen, efforts, err := d.settleModel(ctx, srv, model, usable)
	if err != nil {
		return false, err
	}
	if seen.has(model) {
		return d.checkEffort(model, effort, efforts)
	}
	msg := fmt.Sprintf("create: model %q is not in the runtime's own catalog", model)
	if near := seen.closest(model, 3); len(near) > 0 {
		msg += "; closest: " + strings.Join(quoteAll(near), ", ")
	}
	// muster #451: a model on the provider the machine's sign-in serves is missing
	// because of the sign-in when it is not working, and nothing else says so.
	msg += d.grantHint(model)
	return false, &fleet.Error{Kind: fleet.ErrorInvalid, Message: msg, Machine: d.machine}
}

// checkEffort refuses a create that pins a reasoning effort the model does not
// take (muster #657). efforts is the accepted values the runtime's own catalog
// named, keyed by "provider/model".
//
// An empty effort is no pin. A model absent from efforts is one the read
// carried no effort names for — one this driver could not parse down to the
// variants — so nothing is refused: absence of evidence is not
// evidence of absence (§5.7), and the create carries the effort and reports the
// pin unresolved, exactly as it does for a model it could not judge. A model
// present with an empty list is one the runtime listed and named no effort for,
// so it takes none, and a pinned effort is refused `unsupported` — never
// silently dropped, which is the whole point of §2.1.
//
// It also reports whether the effort was CHECKED against the model's listed
// values (true when the catalog named them), which the session keeps: the
// runtime's record of a turn names a variant it cannot run, so only a checked
// effort resolves the pin from that record (muster #657).
func (d *Driver) checkEffort(model, effort string, efforts map[string][]string) (bool, error) {
	if effort == "" {
		return false, nil
	}
	vals, known := efforts[model]
	if !known {
		return false, nil
	}
	if len(vals) == 0 {
		return true, &fleet.Error{
			Kind: fleet.ErrorUnsupported,
			Message: fmt.Sprintf("create: model %q takes no reasoning effort (the runtime names none for it); "+
				"drop effort or pick a model that takes one", model),
			Machine: d.machine,
		}
	}
	for _, v := range vals {
		if v == effort {
			return true, nil
		}
	}
	return true, &fleet.Error{
		Kind: fleet.ErrorUnsupported,
		Message: fmt.Sprintf("create: model %q does not take reasoning effort %q; it takes: %s",
			model, effort, strings.Join(quoteAll(vals), ", ")),
		Machine: d.machine,
	}
}

// wireConfig is the subset of the runtime's GET /config this driver reads: the
// model the runtime is configured to use when a session names none.
type wireConfig struct {
	Model *string `json:"model"`
}

// readConfiguredModel asks the session's own server which model its merged
// configuration names as the default, for the session's directory (a project may
// configure its own). known is false when the runtime gave no usable answer — the
// endpoint is absent, it answered an error, or its body is not an object — which
// is "this driver could not tell", never "none configured". model is empty for an
// object that names none. A server that does not answer at all is an error.
func (d *Driver) readConfiguredModel(ctx context.Context, srv *server, cwd fleet.AbsolutePath) (model string, known bool, err error) {
	var wire wireConfig
	path := "/config?directory=" + url.QueryEscape(string(cwd))
	if err := d.do(ctx, srv, "GET", path, nil, &wire); err != nil {
		if isUnreachable(err) {
			return "", false, err
		}
		return "", false, nil
	}
	if wire.Model == nil {
		return "", true, nil
	}
	return *wire.Model, true, nil
}

// checkUnpinnedDefault refuses a create that pins no model when the policy
// judges single models and the model the runtime would run it on is not one it
// allows (muster #401).
//
// Without a pin the runtime picks: the model its configuration names, else a
// default of one of the providers it lists. A provider-only policy needs no
// check — the provider is already one the operator allowed — but a policy that
// allows some models of a provider cannot say the same of whatever the runtime
// picks, and the session's own configuration cannot carry model rules to stop it.
// So the pick is learned first, from this server, and judged:
//
//   - a model the configuration names (for the session's directory) is the pick;
//   - else every provider the first catalog answer lists contributes the default
//     that answer names for it. The providers are not narrowed to the allowed
//     ones: the runtime chooses among everything it lists, and in an isolated
//     session the file has already narrowed that list.
//
// Every candidate must be allowed. Where the pick cannot be learned — no catalog
// answer, no readable configuration, a listed provider with no default named —
// the create is refused, in the repo's fail-closed posture for this policy: the
// operator who wrote model rules is asking for exactly this, and the refusal says
// to pin a model. The turn-time check (state.go) stays the backstop for a pick
// that turns out different from the one judged here.
func (d *Driver) checkUnpinnedDefault(ctx context.Context, srv *server, cwd fleet.AbsolutePath, answer catalogAnswer, read catalogRead) error {
	if !d.providers.narrowsModels() {
		return nil
	}
	configured, known, err := d.readConfiguredModel(ctx, srv, cwd)
	if err != nil {
		return err
	}
	var candidates []string
	var why string
	switch {
	case known && configured != "":
		candidates = []string{configured}
	case read != catalogListed:
		why = "the runtime did not list its models"
		if !known {
			why += " and its configuration could not be read"
		}
	default:
		providers := map[string]bool{}
		for _, id := range answer.ids {
			providers[providerOfModel(id)] = true
		}
		names := make([]string, 0, len(providers))
		for p := range providers {
			names = append(names, p)
		}
		sort.Strings(names)
		for _, p := range names {
			def := answer.defaults[p]
			if def == "" {
				candidates = nil
				why = fmt.Sprintf("the runtime named no default model for %q", p)
				break
			}
			candidates = append(candidates, p+"/"+def)
		}
		if why == "" && !known {
			// The listed defaults answer only where nothing is configured, and the
			// configuration could not be read to say nothing is.
			candidates, why = nil, "the runtime's configuration could not be read, and it may name a model of its own"
		}
	}
	if why != "" {
		return &fleet.Error{
			Kind: fleet.ErrorUnsupported,
			Message: fmt.Sprintf("create: no model was pinned, and this machine allows only some models, so the runtime's default "+
				"must be known to be allowed; it could not be learned (%s). Pin a model this machine allows (allowed: %s)",
				why, d.providers.describe()),
			Machine: d.machine,
		}
	}
	for _, c := range candidates {
		provider, id, _ := strings.Cut(c, "/")
		v, rule := d.providers.judge(provider, id)
		var reason string
		switch v {
		case permitted:
			continue
		case modelDenied:
			reason = "is denied by " + rule + " on this machine"
		case modelNotAllowed:
			reason = fmt.Sprintf("is on provider %q, where this machine allows only some models and none matches it", provider)
		default:
			reason = fmt.Sprintf("is on provider %q, which this machine does not allow", provider)
		}
		return &fleet.Error{
			Kind: fleet.ErrorUnsupported,
			Message: fmt.Sprintf("create: no model was pinned, and the runtime's default model %q %s; "+
				"pin a model this machine allows (allowed: %s)", c, reason, d.providers.describe()),
			Machine: d.machine,
		}
	}
	return nil
}

// settleModel asks the runtime for its catalog again, every catalogPoll for up
// to catalogSettle, until an answer lists model. first is what the answer that
// did not list it contained (already within the provider policy). It returns
// every id any answer listed, so the caller can both accept a model one of them
// listed and suggest from all of them, and the effort values those answers named
// per id (the union), so a model accepted from a later answer is judged against
// what that answer said of its efforts.
//
// An answer that is not a listing (the endpoint failed, or listed nothing) adds
// nothing and is waited out like any other; the one error it returns is a server
// that stopped answering, which the create would fail on anyway, or the
// caller's own context ending, which must not read as a model refusal.
func (d *Driver) settleModel(ctx context.Context, srv *server, model string, first modelCatalog) (modelCatalog, map[string][]string, error) {
	seen := first
	efforts := map[string][]string{}
	after := d.catalogWindow
	if after == nil {
		after = time.After
	}
	window := after(d.catalogSettle)
	tick := time.NewTicker(d.catalogPoll)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, nil, &driver.StepTimeout{Step: stepCatalog, Err: ctx.Err()}
		case <-window:
			return seen, efforts, nil
		case <-tick.C:
		}
		answer, read, err := d.readCatalog(ctx, srv)
		if err != nil {
			if ctx.Err() != nil {
				return nil, nil, &driver.StepTimeout{Step: stepCatalog, Err: ctx.Err()}
			}
			return nil, nil, err
		}
		if read != catalogListed {
			continue
		}
		seen = seen.union(answer.ids.within(d.providers))
		mergeEfforts(efforts, answer.efforts)
		if seen.has(model) {
			return seen, efforts, nil
		}
	}
}

// mergeEfforts adds each id's effort values from src into dst, unioning the
// values per id so a later answer cannot erase one an earlier answer named.
func mergeEfforts(dst, src map[string][]string) {
	for id, vals := range src {
		have := dst[id]
		for _, v := range vals {
			if !effortListHas(have, v) {
				have = append(have, v)
			}
		}
		sort.Strings(have)
		dst[id] = have
	}
}

// effortListHas reports whether want is one of the values in in.
func effortListHas(in []string, want string) bool {
	for _, s := range in {
		if s == want {
			return true
		}
	}
	return false
}

// noUsableProvider is the refusal for a runtime that offers nothing the policy
// allows. listed is what the runtime did list (empty when it listed nothing), so
// the reason can say which providers were skipped.
func (d *Driver) noUsableProvider(listed modelCatalog) error {
	msg := "create: no model provider is usable: the runtime lists none that this machine allows (allowed: " +
		d.providers.describe() + ")"
	if len(listed) > 0 {
		usable := map[string]bool{}
		for _, id := range listed.within(d.providers) {
			usable[providerOfModel(id)] = true
		}
		seen := map[string]bool{}
		var skipped, narrowed []string
		for _, id := range listed {
			p := providerOfModel(id)
			if seen[p] {
				continue
			}
			seen[p] = true
			skipped = append(skipped, p)
			// A provider the policy allows, whose listed models the policy's model
			// rules all leave out: not skipped for its provider, and the reason
			// reads differently.
			if d.providers.permits(p) && !usable[p] {
				narrowed = append(narrowed, p)
			}
		}
		msg += "; it lists only " + strings.Join(quoteAll(skipped), ", ")
		if len(narrowed) > 0 {
			msg += `; every model it lists on ` + strings.Join(quoteAll(narrowed), ", ") +
				` is outside the models this machine allows`
		}
	} else {
		msg += "; it lists no provider at all, so the session has no credential for any"
	}
	msg += ". Give the session a credential for an allowed provider, or change the operator's provider setting; " +
		"a session is never started on a provider nobody chose"
	// muster #451: when the provider the machine's sign-in serves is the one with no
	// credential, the sign-in is the reason and nothing else in this message says so.
	msg += d.grantHint(grant.ProviderOpenAI + "/")
	return &fleet.Error{Kind: fleet.ErrorUnsupported, Message: msg, Machine: d.machine}
}

// checkModelProvider refuses, before anything is started, a model the policy
// does not allow: one on a provider it does not allow, one a deny matches, or
// one on a provider it allows only for other models.
func (d *Driver) checkModelProvider(model string) error {
	provider, id, _ := strings.Cut(model, "/")
	v, rule := d.providers.judge(provider, id)
	var msg string
	switch v {
	case permitted:
		return nil
	case modelDenied:
		msg = fmt.Sprintf("create: model %q is denied by %s on this machine (allowed: %s)",
			model, rule, d.providers.describe())
	case modelNotAllowed:
		msg = fmt.Sprintf("create: model %q is on provider %q, where this machine allows only some models and none matches it (allowed: %s)",
			model, provider, d.providers.describe())
	default:
		msg = fmt.Sprintf("create: model %q is on provider %q, which this machine does not allow (allowed: %s)",
			model, provider, d.providers.describe())
	}
	return &fleet.Error{Kind: fleet.ErrorUnsupported, Message: msg, Machine: d.machine}
}

func quoteAll(in []string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = fmt.Sprintf("%q", s)
	}
	return out
}
