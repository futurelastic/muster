package opencode

import (
	"context"
	"encoding/json"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/futurelastic/muster/internal/driver"
)

// The 2.x configuration, catalog and tool-server translation table (muster
// #701, docs/adr/575).
//
// This file is the config part of the seam the launch part started
// (wire2_session.go): it registers the 1.x routes this part's call sites ask in
// and reshapes the 2.x answers back into the 1.x shapes they decode, so the call
// sites in agents.go, operatortoolservers.go and catalog.go keep the shapes they
// were written against. It registers its OWN routes, so no other part edits this
// file, and no key here is registered twice (registerWire2Route panics at
// package init on a duplicate).
//
// The model catalog is NOT a route swap, and this file registers no
// `/config/providers` route on purpose: ADR 575 measured that 2.x has no route
// that lists a provider the configuration defines, and the catalog needs three
// sources — the configuration document (for a configured provider), and the
// provider and model routes (for the rest). A seam route is one request and one
// answer; a three-source read is fetchCatalog's job, in catalog.go, which reads
// `/api/config` through the `/config` route below and the two raw routes
// directly.
//
// `GET /agent` is deliberately NOT registered here. The permission part (#697)
// owns that route on 2.x — it also needs it to read an agent's permissions — and
// registering it again would panic at package init and duplicate the symbols
// that part declares. The `/agent` reads this driver makes (agents.go) are
// served over the seam by that part.

func init() {
	// GET /config is both the configured model (readConfiguredModel) and the
	// configuration document the catalog reads for a provider it defines. 2.x
	// moved the 1.x directory query to `?location[directory]=` (ADR 575), and the
	// answer is a list of directory and document entries, not one object: every
	// document entry is merged into the 1.x shape (wire2ConfigRoute).
	registerWire2Route("GET", "/config", wire2Route{
		toRequest:    wire2LocationRequest,
		fromResponse: wire2ConfigRoute,
	})
	// GET /mcp: 2.x answers an array of {name, status:{status}} where 1.x
	// answered one object keyed by server name, and its directory is
	// `?location[directory]=` too (ADR 575 lists /config, /agent and /mcp
	// together).
	registerWire2Route("GET", "/mcp", wire2Route{
		toRequest:    wire2LocationRequest,
		fromResponse: wire2MCPRoute,
	})
	// The two raw 2.x catalog routes the merge reads: they have no 1.x spelling,
	// so they are registered under their own names, unwrapping `{data:...}` and
	// leaving the body otherwise untouched for catalog.go to parse.
	registerWire2Route("GET", "/api/provider", wire2Route{
		toRequest:    wire2IdentityRequest,
		fromResponse: wire2UnwrapRoute,
	})
	registerWire2Route("GET", "/api/model", wire2Route{
		toRequest:    wire2IdentityRequest,
		fromResponse: wire2UnwrapRoute,
	})
}

// wire2IdentityRequest sends a path that is already a 2.x one unchanged (the raw
// catalog routes, whose 1.x name is their 2.x name).
func wire2IdentityRequest(method, path string, body any) (string, any) {
	return path, body
}

// wire2UnwrapRoute strips the `{data:...}` wrapper and hands the body back for
// the caller to parse: the raw catalog routes have no 1.x shape to build.
func wire2UnwrapRoute(path string, raw []byte) ([]byte, error) {
	return wire2Unwrap(raw), nil
}

// wire2LocationRequest is the toRequest of the routes 2.x serves with the
// directory as `?location[directory]=` where 1.x sent `?directory=`, under
// `/api`: GET /config and /mcp (ADR 575 lists /agent with them, but that route
// belongs to the permission part, #697). Measured on 2.6.6: `?location=<dir>` is
// refused `400 Expected object at ["location"]`; only the bracketed form answers.
// The brackets are written literally, not through url.Values, which would
// percent-encode them (`location%5Bdirectory%5D`) — the form measured is the
// literal one. A read with no directory (the catalog's broad read) keeps its path
// without a location.
func wire2LocationRequest(method, path string, body any) (string, any) {
	p, q := splitPath(path)
	dir := q.Get("directory")
	if dir == "" {
		return "/api" + p + querySuffix(q), body
	}
	q.Del("directory")
	loc := "location[directory]=" + url.QueryEscape(dir)
	if rest := q.Encode(); rest != "" {
		loc += "&" + rest
	}
	return "/api" + p + "?" + loc, body
}

// wire2ConfigRoute maps the 2.x configuration answer — a list of
// `{type:"directory", ...}` and `{type:"document", info}` entries — to the 1.x
// configuration object. Measured on 2.6.6: the list holds SEVERAL document
// entries, in precedence order — the service's own file (permissions, policies,
// tool servers), the project's `opencode.json`, then the inline configuration —
// so every document is merged, later entries taking over earlier ones, rather
// than the first being returned (which named only the service's own provider and
// hid the configured one). `providers` is unioned across documents; every other
// key takes the last document that names it.
//
// `policies` is the exception, and the one this driver reads back out (muster
// #710): measured on 2.6.6, the HIGHER-precedence document wins a provider's
// rule, not the last one, and within one document the LAST matching rule wins
// (`deny *` then `allow stub` allows stub). So the documents' `policies` are
// flattened in reverse precedence order — lowest first — which makes a plain
// last-match-wins read of the flat list agree with the runtime (a denied
// provider is one no route ever lists, and the catalogue wait must not wait for
// it). Every other key keeps the last-document-wins merge.
//
// The 2.x `model` is an object `{providerID, model}`; the 1.x shape the caller
// decodes is the `provider/model` string, so it is rewritten here, in the seam.
// A body that is not such a list is handed back untouched, so the caller reads it
// as "could not tell"; a list with no document entry becomes an empty object,
// which is a document that names nothing (a readable "none configured").
func wire2ConfigRoute(path string, raw []byte) ([]byte, error) {
	body := wire2Unwrap(raw)
	var list []map[string]json.RawMessage
	if err := json.Unmarshal(body, &list); err != nil {
		return body, nil
	}
	merged := map[string]json.RawMessage{}
	// policyDocs holds each document's policies in the list's own precedence
	// order (highest first); they are flattened reversed at the end.
	var policyDocs [][]wire2PolicyEntry
	found := false
	for _, e := range list {
		var typ string
		_ = json.Unmarshal(e["type"], &typ)
		if typ != "document" {
			continue
		}
		found = true
		info, ok := e["info"]
		if !ok {
			continue
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(info, &fields); err != nil {
			continue
		}
		for k, v := range fields {
			switch k {
			case "providers":
				merged[k] = wire2MergeProviders(merged[k], v)
				continue
			case "policies":
				if ps := wire2PolicyEntries(v); len(ps) > 0 {
					policyDocs = append(policyDocs, ps)
				}
				continue
			}
			merged[k] = v
		}
	}
	if !found {
		return []byte("{}"), nil
	}
	if len(policyDocs) > 0 {
		flat := make([]wire2PolicyEntry, 0, len(policyDocs))
		for i := len(policyDocs) - 1; i >= 0; i-- {
			flat = append(flat, policyDocs[i]...)
		}
		merged["policies"], _ = json.Marshal(flat)
	}
	if m, ok := merged["model"]; ok {
		if s, ok := wire2ModelRef(m); ok {
			merged["model"], _ = json.Marshal(s)
		} else {
			// A model object this driver cannot read is dropped rather than
			// handed on in the wrong shape: absent is the readable "none named",
			// which is how the caller already treats a document with no model.
			delete(merged, "model")
		}
	}
	out, err := json.Marshal(merged)
	if err != nil {
		return []byte("{}"), nil
	}
	return out, nil
}

// wire2ModelRef reads a 2.x `model` value as the "provider/model" string the 1.x
// shape carries. It accepts the measured object `{providerID, model}` (also the
// 1.x spellings `{provider, id}` / `{modelID}`), and a plain string already in
// that form. ok is false when no provider and model can be read, so the caller
// drops the field rather than guess.
func wire2ModelRef(raw json.RawMessage) (string, bool) {
	if s, ok := wire2String(raw); ok {
		if s == "" {
			return "", false
		}
		return s, true
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return "", false
	}
	provider, id := "", ""
	if p, ok := wire2String(obj["providerID"]); ok {
		provider = p
	}
	if p, ok := wire2String(obj["provider"]); ok && provider == "" {
		provider = p
	}
	if m, ok := wire2String(obj["model"]); ok {
		id = m
	}
	if m, ok := wire2String(obj["modelID"]); ok && id == "" {
		id = m
	}
	if provider == "" || id == "" {
		return "", false
	}
	return provider + "/" + id, true
}

// wire2MergeProviders unions two 2.x `providers` values into one object keyed by
// provider id, a provider named in both taking under's entry (under is the
// higher-precedence document). Each value is normalised first, so an array of
// `{id, ...}` entries merges with an object just as well; a value that is neither
// is dropped rather than turned into a wrong shape.
func wire2MergeProviders(over, under json.RawMessage) json.RawMessage {
	m := wire2ProvidersObject(over)
	u := wire2ProvidersObject(under)
	if len(m) == 0 && len(u) == 0 {
		return nil
	}
	for k, v := range u {
		m[k] = v
	}
	out, err := json.Marshal(m)
	if err != nil {
		return nil
	}
	return out
}

// wire2ProvidersObject reads a 2.x `providers` value as an object keyed by
// provider id. The measured shape is already that; an array of `{id, ...}`
// entries is accepted defensively and keyed by its `id`.
func wire2ProvidersObject(raw json.RawMessage) map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	if len(raw) == 0 {
		return out
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err == nil {
		return obj
	}
	var arr []json.RawMessage
	if err := json.Unmarshal(raw, &arr); err != nil {
		return out
	}
	for _, e := range arr {
		var em map[string]json.RawMessage
		if err := json.Unmarshal(e, &em); err != nil {
			continue
		}
		if id, ok := wire2String(em["id"]); ok && id != "" {
			out[id] = e
		}
	}
	return out
}

// wire2VariantState is what a 2.x catalog source said about one variant's
// `settings` (muster #710). The runtime applies a variant's effect from its
// `settings`, not from the variant's id: a variant whose `settings` is present
// and empty applies nothing, so a create must not count it as a reachable
// effort even though the runtime lists it (measured on 2.6.6: a `turbo` variant
// with `"settings":{}` is accepted at create and sends no reasoning effort).
type wire2VariantState int

const (
	// wire2VariantUnknown: the source named the variant but no `settings` key at
	// all — it did not say whether the variant applies anything, so the create
	// keeps it (§5.7).
	wire2VariantUnknown wire2VariantState = iota
	// wire2VariantEmpty: `settings` is present and empty — the variant applies
	// nothing, so it is not a value the model takes.
	wire2VariantEmpty
	// wire2VariantSet: `settings` is present and carries at least one key —
	// whatever its name, the variant applies something, so the effort reaches
	// the provider.
	wire2VariantSet
)

// wire2ModelFacts is what one 2.x catalog source said about a single model
// (muster #710): the reasoning-effort variants it names, what it said about each
// one's `settings`, and whether the source named any variants at all.
//
// named distinguishes the two absences the 1.x catalog does not have to tell
// apart, because on 2.x the runtime invents a variant set when the operator
// declares none (measured on 2.6.6): a model the source listed with NO
// `variants` key is named=false — the source did not say, and the runtime may
// auto-generate a set at run time — which the create reads as "could not tell"
// and carries the effort rather than refuse it (§5.7). named=true with an empty
// list is a positive "the source named variants and there are none", so the
// model takes no effort.
type wire2ModelFacts struct {
	states map[string]wire2VariantState
	named  bool
	// name is the model's display name (muster #997), "" where the source gave
	// none. It has nothing to do with named, which is about the variants.
	name string
}

// wire2ProviderFacts is a 2.x catalog source's provider id to the facts of each
// model it lists.
type wire2ProviderFacts map[string]map[string]wire2ModelFacts

// takes returns the effort values the model accepts: the variants it named whose
// `settings` say the variant applies something. A named variant with no
// `settings` key is kept — the source did not say, so the create carries it
// (§5.7) — but a variant whose `settings` is present and empty is dropped, so a
// pinned effort the runtime would silently drop is refused at create instead
// (muster #710).
func (f wire2ModelFacts) takes() []string {
	out := make([]string, 0, len(f.states))
	for id, st := range f.states {
		if st != wire2VariantEmpty {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// wire2Variants reads a 2.x model's `variants` as the effort values it names and
// what each says about its settings. Measured on 2.6.6: an array of
// `{id, settings}` — the runtime normalises the operator's object form into this
// — e.g. `[{"id":"high","settings":{"reasoningEffort":"high"}}]`, where the `id`
// is the effort value and `settings` is the effect the variant applies. An
// object keyed by id (the operator's own spelling) is accepted defensively, its
// value read as the settings. named is false when the value is absent or is
// neither shape: the source did not say, which is never "takes none" (the
// runtime auto-generates a set when none is declared).
func wire2Variants(raw json.RawMessage) (states map[string]wire2VariantState, named bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var arr []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &arr); err == nil {
		out := map[string]wire2VariantState{}
		for _, e := range arr {
			if id, ok := wire2String(e["id"]); ok && id != "" {
				settings, present := e["settings"]
				out[id] = wire2SettingsState(settings, present)
			}
		}
		return out, true
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err == nil {
		out := map[string]wire2VariantState{}
		for id, settings := range obj {
			out[id] = wire2SettingsState(settings, true)
		}
		return out, true
	}
	return nil, false
}

// wire2SettingsState classifies one variant's `settings`. present is whether the
// key was there at all: an absent key is wire2VariantUnknown ("did not say",
// kept). A present `settings` this driver can read as an object is empty (the
// variant applies nothing) or set (it applies something); a present value in any
// other shape did not say, so it is kept as unknown too. The key's name is never
// read: another provider may spell its effort differently, so any non-empty
// `settings` counts (muster #710).
func wire2SettingsState(raw json.RawMessage, present bool) wire2VariantState {
	if !present {
		return wire2VariantUnknown
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return wire2VariantUnknown
	}
	if len(obj) == 0 {
		return wire2VariantEmpty
	}
	return wire2VariantSet
}

// wire2ModelFactsFromEntry reads one model entry's effort facts from its
// `variants`. An entry this driver cannot read as an object names no variants
// (named=false), which is "did not say".
func wire2ModelFactsFromEntry(raw json.RawMessage) wire2ModelFacts {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return wire2ModelFacts{}
	}
	states, named := wire2Variants(obj["variants"])
	name, _ := wire2String(obj["name"])
	return wire2ModelFacts{states: states, named: named, name: name}
}

// wire2MergeFacts unions two sources' facts for one model: the model is named
// when either source named variants, and each variant is the stronger of what
// the two said. A variant one source knows is empty stays empty even if another
// named it with settings (muster #710): the known-empty answer is the one that
// would make a create accept an effort that never reaches the provider, so the
// union must not undo it. Otherwise a named variant is kept (set beats unknown).
func wire2MergeFacts(have, add wire2ModelFacts) wire2ModelFacts {
	// The later source wins a name: the model route is read last, and it is the
	// runtime's own merged view of its catalogue and its configuration.
	if add.name != "" {
		have.name = add.name
	}
	if !add.named {
		return have
	}
	have.named = true
	if have.states == nil {
		have.states = map[string]wire2VariantState{}
	}
	for id, st := range add.states {
		have.states[id] = wire2MergeVariantState(have.states[id], st)
	}
	return have
}

// wire2MergeVariantState is the union of what two sources said about one variant:
// a known-empty answer wins over anything else (the create must refuse an effort
// one source knows applies nothing), otherwise a set answer wins over an unknown
// one. An absent id reads as the zero value, wire2VariantUnknown, which is the
// "did not say" a fresh source adds.
func wire2MergeVariantState(a, b wire2VariantState) wire2VariantState {
	switch {
	case a == wire2VariantEmpty || b == wire2VariantEmpty:
		return wire2VariantEmpty
	case a == wire2VariantSet || b == wire2VariantSet:
		return wire2VariantSet
	default:
		return wire2VariantUnknown
	}
}

// wire2ConfigDocument is the subset of a 2.x configuration document's `info`
// this driver reads: the providers the configuration defines and the provider
// rules (`policies`) that say which of them the runtime will use.
type wire2ConfigDocument struct {
	Providers json.RawMessage `json:"providers"`
	// Policies is the flattened policy list wire2ConfigRoute emits (see there):
	// the documents' rules in evaluation order, so a plain last-match-wins read
	// is what the runtime does.
	Policies json.RawMessage `json:"policies"`
}

// wire2PolicyEntry is one 2.x configuration `policies` entry (muster #710).
// Measured on 2.6.6, `disabled_providers`, `enabled_providers` and the driver's
// own provider policy all arrive as `{action:"provider.use", effect, resource}`,
// where `resource` is a pattern over provider ids, carried as written
// (wire2ResourceMatches, muster #748), and `effect` is `allow` or `deny`.
type wire2PolicyEntry struct {
	Action   string `json:"action"`
	Effect   string `json:"effect"`
	Resource string `json:"resource"`
}

// wire2PolicyEntries reads a `policies` value as its entries. A value this
// driver cannot read as such an array yields none: an unreadable rule is not a
// rule, so it decides nothing (the catalogue wait then falls to the per-server
// window, which pays at most once — muster #710).
func wire2PolicyEntries(raw json.RawMessage) []wire2PolicyEntry {
	if len(raw) == 0 {
		return nil
	}
	var arr []wire2PolicyEntry
	if err := json.Unmarshal(raw, &arr); err != nil {
		return nil
	}
	return arr
}

// wire2ConfigPolicies reads the `policies` wire2ConfigRoute flattened into the
// configuration document (wire2ConfigRoute), in evaluation order. A document
// that cannot be read yields none, which denies nothing.
func wire2ConfigPolicies(doc []byte) []wire2PolicyEntry {
	if len(doc) == 0 {
		return nil
	}
	var d wire2ConfigDocument
	if err := json.Unmarshal(doc, &d); err != nil {
		return nil
	}
	return wire2PolicyEntries(d.Policies)
}

// wire2ResourceMatches reports whether a 2.x rule's `resource` pattern matches
// s, as the runtime matches it (muster #748, measured on 2.6.6): "*" is any run
// of characters (none, and "/", included), "?" is exactly one, a `\` on either
// side reads as "/", a pattern ending in " *" also matches without that tail,
// and every other character matches itself, case-sensitively. So there are no
// classes, no braces and no escape.
//
// It is not matchGlob: that one is the grammar of the driver's OWN provider
// policy, which gives "?" and `\` no meaning.
//
// The runtime matches a permission rule's `action` the same way, so the proof of
// an `auto` session's denies reads actions with this too (muster #798).
func wire2ResourceMatches(pattern, s string) bool {
	slash := func(v string) string { return strings.ReplaceAll(v, `\`, "/") }
	expr := regexp.QuoteMeta(slash(pattern))
	expr = strings.ReplaceAll(expr, `\*`, ".*")
	expr = strings.ReplaceAll(expr, `\?`, ".")
	if head, ok := strings.CutSuffix(expr, " .*"); ok {
		expr = head + "( .*)?"
	}
	matched, err := regexp.MatchString("(?s)^"+expr+"$", slash(s))
	return err == nil && matched
}

// wire2ProviderDenied reports whether the configuration's policies deny using
// provider, by the runtime's own rule (measured on 2.6.6, muster #710): a
// `provider.use` entry whose `resource` pattern matches the provider
// (wire2ResourceMatches, muster #748) applies to it, and the LAST match wins
// (`deny *` then `allow stub` allows stub). An entry this driver cannot read —
// another `action`, an `effect` it does not know — does not match, so it denies
// nothing; a provider no entry matches is not denied.
func wire2ProviderDenied(policies []wire2PolicyEntry, provider string) bool {
	denied := false
	for _, p := range policies {
		if p.Action != "provider.use" {
			continue
		}
		if !wire2ResourceMatches(p.Resource, provider) {
			continue
		}
		switch p.Effect {
		case "deny":
			denied = true
		case "allow":
			denied = false
		}
	}
	return denied
}

// wire2ConfigProviders reads the `providers` a 2.x configuration document names,
// as provider id to the facts of each model id it lists. ok is false when the
// document is not an object this driver can read (so the source is unknown,
// never empty); a document that names no providers is (nil, true).
//
// muster #710: the document is where 2.x carries a model's declared reasoning
// efforts (`variants`) at first read, before any turn has loaded the provider —
// the only source available to a create on a fresh server.
func wire2ConfigProviders(doc []byte) (wire2ProviderFacts, bool) {
	if len(doc) == 0 {
		return nil, false
	}
	var d wire2ConfigDocument
	if err := json.Unmarshal(doc, &d); err != nil {
		return nil, false
	}
	if len(d.Providers) == 0 {
		return nil, true
	}
	return wire2ProviderSet(d.Providers)
}

// wire2MCPRoute maps the 2.x tool-server answer — an array of
// `{name, status:{status}}` — to the 1.x map keyed by server name, which
// checkToolServers decodes as `map[string]{status}`. A body that is not such an
// array (already a map, say) is handed back untouched.
func wire2MCPRoute(path string, raw []byte) ([]byte, error) {
	body := wire2Unwrap(raw)
	var list []struct {
		Name   string `json:"name"`
		Status struct {
			Status string `json:"status"`
		} `json:"status"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return body, nil
	}
	out := make(map[string]map[string]any, len(list))
	for _, e := range list {
		if e.Name == "" {
			continue
		}
		out[e.Name] = map[string]any{"status": e.Status.Status}
	}
	return json.Marshal(out)
}

// wire2ProviderSet reads a 2.x list of providers as provider id to its model
// facts. Two spellings are accepted, because the non-empty shape was not measured
// when the model ids were all that was read (ADR 575 recorded only that
// `/api/provider` returned `[]` for a configured provider): an array of
// `{id, models}` entries (the measured `/api/provider` shape, whose entries carry
// no `models` — a provider known with no models), and an object keyed by provider
// id whose value is `{models}` or a bare list of models (the measured
// `/api/config` document shape). ok is false when neither parses, which the
// caller reads as this source being unknown.
func wire2ProviderSet(raw []byte) (wire2ProviderFacts, bool) {
	out := wire2ProviderFacts{}
	if len(raw) == 0 {
		return out, true
	}
	// An array of provider entries.
	var arr []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &arr); err == nil {
		for _, e := range arr {
			id, _ := wire2String(e["id"])
			if id == "" {
				continue
			}
			out[id] = wire2ModelSet(e["models"])
		}
		return out, true
	}
	// An object keyed by provider id: the value is a provider object.
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, false
	}
	for id, v := range obj {
		var pm map[string]json.RawMessage
		if err := json.Unmarshal(v, &pm); err == nil {
			if models, ok := pm["models"]; ok {
				out[id] = wire2ModelSet(models)
				continue
			}
		}
		// The value may be a bare list of model ids.
		out[id] = wire2ModelSet(v)
	}
	return out, true
}

// wire2ModelSet reads a provider's models as model id to its effort facts. It
// accepts the same spellings wireProviders does on 1.x (an object keyed by model
// id) and, defensively, an array of ids or of `{id}` objects.
func wire2ModelSet(raw json.RawMessage) map[string]wire2ModelFacts {
	out := map[string]wire2ModelFacts{}
	if len(raw) == 0 {
		return out
	}
	var byID map[string]json.RawMessage
	if err := json.Unmarshal(raw, &byID); err == nil {
		for id, entry := range byID {
			out[id] = wire2ModelFactsFromEntry(entry)
		}
		return out
	}
	var ids []json.RawMessage
	if err := json.Unmarshal(raw, &ids); err != nil {
		return out
	}
	for _, e := range ids {
		if id, ok := wire2String(e); ok && id != "" {
			out[id] = wire2ModelFacts{}
			continue
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(e, &obj); err == nil {
			if id, ok := wire2String(obj["id"]); ok && id != "" {
				out[id] = wire2ModelFactsFromEntry(e)
			}
		}
	}
	return out
}

// wire2ModelList reads the 2.x `/api/model` answer as provider id to its model
// facts. Measured on 2.6.6 as an array of model entries carrying `providerID`,
// `id` and `variants`; an element that names the provider (providerID, or a
// provider/model single string) is read, and a body that yields no providers is
// returned as unknown so it can never turn a listing into a false "empty".
func wire2ModelList(raw []byte) (wire2ProviderFacts, bool) {
	var arr []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &arr); err != nil {
		return nil, false
	}
	out := wire2ProviderFacts{}
	for _, e := range arr {
		provider, id := "", ""
		if p, ok := wire2String(e["providerID"]); ok {
			provider = p
		}
		if p, ok := wire2String(e["provider"]); ok && provider == "" {
			provider = p
		}
		if m, ok := wire2String(e["id"]); ok {
			id = m
		}
		if id2, ok := wire2String(e["modelID"]); ok && id == "" {
			id = id2
		}
		// A single "provider/model" id carries both.
		if provider == "" {
			if slash := strings.IndexByte(id, '/'); slash > 0 {
				provider, id = id[:slash], id[slash+1:]
			}
		}
		if provider == "" || id == "" {
			continue
		}
		if out[provider] == nil {
			out[provider] = map[string]wire2ModelFacts{}
		}
		states, named := wire2Variants(e["variants"])
		name, _ := wire2String(e["name"])
		out[provider][id] = wire2MergeFacts(out[provider][id], wire2ModelFacts{states: states, named: named, name: name})
	}
	return out, true
}

// wire2String decodes a JSON string, ok false for anything else (a number, an
// object, absent).
func wire2String(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

// fetchCatalogWire2 is the 2.x catalog read (muster #701): the merge of the
// three sources ADR 575 names, in place of the one 1.x `/config/providers`
// request. A source that answers is merged; a source that cannot be read — a
// non-transport failure, or a body in a shape this driver does not know — is
// remembered as unknown, and only a read where EVERY source answered and none
// listed a model is catalogEmpty. A transport failure is unreachable and handed
// up: the create would fail on it anyway.
//
// The configured document is read through the `/config` seam route (the same one
// readConfiguredModel uses); the provider and model routes are the raw 2.x
// routes, read directly because they have no 1.x spelling.
//
// muster #710: right after readiness the provider and model routes answer from
// the model list built into the binary, before this start's configuration is
// loaded into them — the same window muster #384 handles for the start-up read.
// A read taken in that window names the configured provider's models with no
// variants (or not at all), so a create would judge a pinned effort against a
// catalog the runtime has not finished building and report it unchecked. So the
// read is repeated until every provider the configuration document names AND
// does not deny is listed by a route, or wire2WarmupSettle ends. A provider the
// configuration's own `policies` deny is never listed by 2.6.6, so it is not
// waited for: waiting on it would always run to the window (muster #710). The
// last answer is returned either way, so a runtime that never lists a configured
// provider still gets a create, not a hang.
//
// The wait is paid at most once per server: once wire2WarmupSettle has run out
// on a server whose routes still do not list a configured, non-denied provider,
// that server is marked (server.warmupSpent) and every later read returns after
// one read. A policy entry this driver cannot read denies nothing, so it falls
// to this window — and a window paid once, not on every read.
func (d *Driver) fetchCatalogWire2(ctx context.Context, srv *server) (catalogAnswer, catalogRead, error) {
	window := time.NewTimer(wire2WarmupSettle)
	defer window.Stop()
	tick := time.NewTicker(readyPollInterval)
	defer tick.Stop()
	for {
		ans, read, warming, err := d.readCatalogWire2(ctx, srv)
		if err != nil || !warming || srv.warmupSpent.Load() {
			return ans, read, err
		}
		select {
		case <-ctx.Done():
			return ans, read, &driver.StepTimeout{Step: stepCatalog, Err: ctx.Err()}
		case <-window.C:
			srv.warmupSpent.Store(true)
			return ans, read, nil
		case <-tick.C:
		}
	}
}

// wire2WarmupSettle bounds the re-read fetchCatalogWire2 does while the provider
// and model routes are still answering from the model list built into the binary
// (muster #710). The warm-up is short — measured ~200–300 ms on a driver-started
// 2.6.6 server — so this is generous enough to cover a loaded host while keeping
// a create that names a provider the runtime never lists from waiting long. It
// is paid at most once per server (server.warmupSpent), and never for a provider
// the configuration's `policies` deny, which no route lists. A variable so a
// test can shorten it.
var wire2WarmupSettle = 3 * time.Second

// readCatalogWire2 is one read of the three sources fetchCatalogWire2 merges. It
// also reports warming: true when the configuration document names a provider
// that neither the provider nor the model route listed AND the configuration's
// own `policies` do not deny — the signature of a server answering from the list
// built into the binary before its configuration is loaded (muster #384, #710). A
// provider the policies deny is never listed, so it does not count as warming. A
// read that could not be taken at all reports warming false, so an unreachable
// server is handed up rather than polled.
func (d *Driver) readCatalogWire2(ctx context.Context, srv *server) (catalogAnswer, catalogRead, bool, error) {
	providers := wire2ProviderFacts{}
	unknown := false

	// The configuration document: where 2.x names a provider the configuration
	// defines (ADR 575; readConfiguredModel reads the same document's `model`).
	var doc json.RawMessage
	var configured wire2ProviderFacts
	if err := d.do(ctx, srv, "GET", "/config", nil, &doc); err != nil {
		if isUnreachable(err) {
			return catalogAnswer{}, catalogUnknown, false, err
		}
		unknown = true
	} else if ps, ok := wire2ConfigProviders(doc); ok {
		configured = ps
		mergeProviders(providers, ps)
	} else {
		unknown = true
	}

	// listed is every provider a route named, separate from the configuration
	// document's: warming compares the document against it.
	listed := wire2ProviderFacts{}

	// The provider route: every provider the runtime itself lists.
	var provRaw json.RawMessage
	if err := d.do(ctx, srv, "GET", "/api/provider", nil, &provRaw); err != nil {
		if isUnreachable(err) {
			return catalogAnswer{}, catalogUnknown, false, err
		}
		unknown = true
	} else if ps, ok := wire2ProviderSet(provRaw); ok {
		mergeProviders(listed, ps)
		mergeProviders(providers, ps)
	} else {
		unknown = true
	}

	// The model route.
	var modelRaw json.RawMessage
	if err := d.do(ctx, srv, "GET", "/api/model", nil, &modelRaw); err != nil {
		if isUnreachable(err) {
			return catalogAnswer{}, catalogUnknown, false, err
		}
		unknown = true
	} else if ps, ok := wire2ModelList(modelRaw); ok {
		mergeProviders(listed, ps)
		mergeProviders(providers, ps)
	} else {
		unknown = true
	}

	ans, read := catalogFromProviders(providers, unknown)
	// A configured provider the runtime's policy denies is never listed by a
	// route, so waiting for it would always run to the window (muster #710): the
	// configuration document's own rules say which those are, and a denied one
	// is not a warm-up still to finish.
	policies := wire2ConfigPolicies(doc)
	warming := false
	for p := range configured {
		if _, ok := listed[p]; ok {
			continue
		}
		if wire2ProviderDenied(policies, p) {
			continue
		}
		warming = true
		break
	}
	return ans, read, warming, nil
}

// mergeProviders adds each provider and model of src into dst, unioning the
// effort facts of a model both sources name.
func mergeProviders(dst, src wire2ProviderFacts) {
	for provider, models := range src {
		if dst[provider] == nil {
			dst[provider] = map[string]wire2ModelFacts{}
		}
		for id, f := range models {
			dst[provider][id] = wire2MergeFacts(dst[provider][id], f)
		}
	}
}

// catalogFromProviders flattens a merged provider map into the answer the
// catalog check reads, and decides what the read came to. Any listed id means
// catalogListed; with none, a source that could not be read at all means
// catalogUnknown (fail-open, "could not tell"), and every source read and empty
// means catalogEmpty (a positive "no provider here is usable").
//
// A model whose source named its efforts contributes an entry to efforts, so a
// create can judge a pinned effort against it (muster #710); a model no source
// named efforts for contributes no key, which checkEffort reads as "could not
// tell" and carries rather than refuse (§5.7). The map is nil when no source
// named any, so a 2.x read of a catalog with no declared variants is still the
// nil map a create treats as unknown.
//
// The defaults stay empty on 2.x: ADR 575 did not measure where a 2.x server
// reports a provider's own default model, so this driver does not name one. An
// unpinned create under a policy that allows only some models is then refused
// (checkUnpinnedDefault), which is the repo's fail-closed posture for that
// policy — pin a model, and it is judged against this catalog.
func catalogFromProviders(providers wire2ProviderFacts, unknown bool) (catalogAnswer, catalogRead) {
	var ans catalogAnswer
	efforts, names := map[string][]string{}, map[string]string{}
	for provider, models := range providers {
		for id, f := range models {
			full := provider + "/" + id
			ans.ids = append(ans.ids, full)
			if f.name != "" {
				names[full] = f.name
			}
			if f.named {
				efforts[full] = f.takes()
			}
		}
	}
	sort.Strings(ans.ids)
	if len(efforts) > 0 {
		ans.efforts = efforts
	}
	if len(names) > 0 {
		ans.names = names
	}
	switch {
	case len(ans.ids) > 0:
		return ans, catalogListed
	case unknown:
		return ans, catalogUnknown
	default:
		return ans, catalogEmpty
	}
}
