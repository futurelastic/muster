package service

import (
	"encoding"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
)

// # Schemas from the wire types (muster #744)
//
// The API description is only worth serving if it cannot say another shape than
// the one the handlers send: the failure it exists for is a caller that guessed
// a bare list where the answer is {"items": […]}. So no schema is written by
// hand. Each one is read off the Go type the handler encodes or decodes, by the
// rules encoding/json follows, and the few things a type's fields do not say are
// listed below, where the build refuses a type that needs an entry and has none.

// schemaUse is how a type is used, which changes what its schema may promise.
type schemaUse int

const (
	// useAnswer is a type the service sends: a field without omitempty is
	// always present.
	useAnswer schemaUse = iota
	// useInput is a type the service reads: decoding requires nothing, so what
	// is required is stated by the route that reads it (apiBody.required).
	useInput
	// useLean is an answer under GET /v1/sessions?detail=summary|list, which
	// leaves out `attach` and every `evidence` (listlean.go).
	useLean
)

// jsonShape is what a type with its own JSON methods encodes, where that is not
// what reflection would read off it.
type jsonShape struct {
	// text marks a named string whose methods only check the value.
	text bool
	// enum lists the values, when the code already has the list.
	enum func() []string
	// always names the fields the marshaler writes even when the Go value is
	// empty: present and never null.
	always []string
}

// reviewedShapes lists every type with its own JSON (un)marshal method that the
// description reaches. A reachable type with such a method and no entry here
// fails the build of the description, and with it the tests: somebody has to
// read the method and say what it writes. A struct entry with nothing set means
// "its fields, as reflection reads them".
var reviewedShapes = map[reflect.Type]jsonShape{
	reflect.TypeFor[fleet.KeyName](): {text: true, enum: func() []string {
		var out []string
		for _, k := range fleet.KeyNames() {
			out = append(out, string(k))
		}
		return out
	}},
	reflect.TypeFor[fleet.Status]():               {text: true},
	reflect.TypeFor[fleet.Confidence]():           {text: true},
	reflect.TypeFor[fleet.Outcome]():              {text: true},
	reflect.TypeFor[fleet.SourceState]():          {text: true},
	reflect.TypeFor[fleet.ControlChannelState]():  {text: true},
	reflect.TypeFor[fleet.PinSource]():            {text: true},
	reflect.TypeFor[fleet.PermissionModeState]():  {text: true},
	reflect.TypeFor[fleet.RuntimeSurfaceSource](): {text: true},
	reflect.TypeFor[fleet.CapabilitySource]():     {text: true},
	reflect.TypeFor[fleet.ConversationSource]():   {text: true},

	reflect.TypeFor[fleet.PinResult]():         {},
	reflect.TypeFor[fleet.ResumeOutcome]():     {},
	reflect.TypeFor[fleet.DeliveryPath]():      {},
	reflect.TypeFor[fleet.DeliveryReceipt]():   {},
	reflect.TypeFor[fleet.PromptDelivery]():    {},
	reflect.TypeFor[fleet.ConversationRef]():   {},
	reflect.TypeFor[fleet.RuntimeSurfaceRef](): {},
	reflect.TypeFor[fleet.TitleSync]():         {},
	reflect.TypeFor[fleet.IdentityAssertion](): {},
	reflect.TypeFor[fleet.RenameAck]():         {},

	reflect.TypeFor[fleet.Session]():        {always: []string{"labels"}},
	reflect.TypeFor[fleet.ClosedSession]():  {always: []string{"labels"}},
	reflect.TypeFor[fleet.RespondSupport](): {always: []string{"kinds"}},
	reflect.TypeFor[fleet.SwitchValues]():   {always: []string{"values"}},
}

var (
	timeType       = reflect.TypeFor[time.Time]()
	rawMessageType = reflect.TypeFor[json.RawMessage]()

	ownJSONMethods = []reflect.Type{
		reflect.TypeFor[json.Marshaler](), reflect.TypeFor[json.Unmarshaler](),
		reflect.TypeFor[encoding.TextMarshaler](), reflect.TypeFor[encoding.TextUnmarshaler](),
	}
)

// fieldKey names one JSON field of one type, for the few fields whose schema the
// Go type does not carry.
type fieldKey struct {
	t    reflect.Type
	name string
}

// schemaGen collects the named schemas a description refers to.
type schemaGen struct {
	components map[string]map[string]any
	// owners is which type each component name was taken by.
	owners map[string]componentOwner
	// overrides replaces the schema of one field.
	overrides map[fieldKey]func(schemaUse) map[string]any
	// deprecated marks one field as leaving, with what a caller uses instead.
	// The mark is added to whatever schema the field has.
	deprecated map[fieldKey]string
	err        error
}

type componentOwner struct {
	t   reflect.Type
	use schemaUse
}

func newSchemaGen() *schemaGen {
	return &schemaGen{
		components: map[string]map[string]any{},
		owners:     map[string]componentOwner{},
		overrides:  map[fieldKey]func(schemaUse) map[string]any{},
		deprecated: map[fieldKey]string{},
	}
}

func (g *schemaGen) fail(format string, args ...any) map[string]any {
	if g.err == nil {
		g.err = fmt.Errorf("openapi: "+format, args...)
	}
	return map[string]any{}
}

// isCollection reports whether t is one of fleet.Collection's instances.
func isCollection(t reflect.Type) bool {
	return t.PkgPath() == reflect.TypeFor[fleet.Error]().PkgPath() && strings.HasPrefix(t.Name(), "Collection[")
}

// of is the schema of t.
func (g *schemaGen) of(t reflect.Type, use schemaUse) map[string]any {
	switch t {
	case timeType:
		return map[string]any{"type": "string", "format": "date-time"}
	case rawMessageType:
		return map[string]any{}
	}
	if t.Kind() == reflect.Pointer {
		return g.of(t.Elem(), use)
	}
	// Collection keeps its fields unexported; its shape is read off the
	// accessors (collectionSchema).
	if isCollection(t) {
		return g.named(t, use)
	}
	shape, reviewed := reviewedShapes[t]
	if !reviewed {
		for _, iface := range ownJSONMethods {
			if t.Implements(iface) || reflect.PointerTo(t).Implements(iface) {
				return g.fail("%s has its own JSON methods and no entry in reviewedShapes", t)
			}
		}
	}
	switch t.Kind() {
	case reflect.Bool:
		return map[string]any{"type": "boolean"}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return map[string]any{"type": "integer"}
	case reflect.Float32, reflect.Float64:
		return map[string]any{"type": "number"}
	case reflect.String:
		s := map[string]any{"type": "string"}
		if shape.enum != nil {
			s["enum"] = shape.enum()
		}
		return s
	case reflect.Slice, reflect.Array:
		if t.Elem().Kind() == reflect.Uint8 {
			return map[string]any{"type": "string", "format": "byte"}
		}
		return map[string]any{"type": "array", "items": g.element(t.Elem(), use)}
	case reflect.Map:
		return map[string]any{"type": "object", "additionalProperties": g.element(t.Elem(), use)}
	case reflect.Interface:
		return map[string]any{}
	case reflect.Struct:
		if shape.text {
			return g.fail("%s is reviewed as a string and is a struct", t)
		}
		return g.named(t, use)
	}
	return g.fail("%s has no JSON shape", t)
}

// element is the schema of a list item or a map value, where a nil pointer is
// written as null.
func (g *schemaGen) element(t reflect.Type, use schemaUse) map[string]any {
	s := g.of(t, use)
	if t.Kind() == reflect.Pointer {
		return nullable(s)
	}
	return s
}

// deprecatedSchema is s marked as deprecated, its description saying what to use
// instead. s may be shared, so it is copied.
func deprecatedSchema(s map[string]any, instead string) map[string]any {
	out := maps.Clone(s)
	out["deprecated"] = true
	out["description"] = instead
	return out
}

// nullable widens s to admit null. A schema that says nothing already does.
func nullable(s map[string]any) map[string]any {
	if len(s) == 0 {
		return s
	}
	if typ, ok := s["type"].(string); ok && s["enum"] == nil {
		out := map[string]any{}
		for k, v := range s {
			out[k] = v
		}
		out["type"] = []string{typ, "null"}
		return out
	}
	return map[string]any{"anyOf": []any{s, map[string]any{"type": "null"}}}
}

// componentName is the name t's schema is filed under. A body type reads as its
// route ("createSessionBody" is CreateSessionInput), and a type that is read and
// sent has one schema for each.
func componentName(t reflect.Type, use schemaUse) string {
	name := t.Name()
	if isCollection(t) {
		name = "CollectionOf" + itemType(t).Name()
	}
	name = strings.TrimSuffix(name, "Body")
	name = strings.ToUpper(name[:1]) + name[1:]
	switch use {
	case useInput:
		name += "Input"
	case useLean:
		name += "Lean"
	}
	return name
}

// named files t's schema under its name, once, and refers to it.
func (g *schemaGen) named(t reflect.Type, use schemaUse) map[string]any {
	if t.Name() == "" {
		return g.fail("%s is an anonymous struct: name it, so the handler and the description share it", t)
	}
	// A lean answer differs only where there is something to leave out.
	if use == useLean && !leavesOut(t, map[reflect.Type]bool{}) {
		use = useAnswer
	}
	name := componentName(t, use)
	ref := map[string]any{"$ref": "#/components/schemas/" + name}
	owner, taken := g.owners[name]
	if taken {
		if owner != (componentOwner{t, use}) {
			return g.fail("two types are both named %s: %s and %s", name, owner.t, t)
		}
		return ref
	}
	g.owners[name] = componentOwner{t, use}
	g.components[name] = map[string]any{} // a type that refers to itself
	if isCollection(t) {
		g.components[name] = g.collectionSchema(t, use)
	} else {
		g.components[name] = g.structSchema(t, use)
	}
	return ref
}

func itemType(collection reflect.Type) reflect.Type {
	items, _ := collection.MethodByName("Items")
	return items.Type.Out(0).Elem()
}

// collectionSchema is the envelope every plural answer is wrapped in, read off
// the type's own accessors.
func (g *schemaGen) collectionSchema(t reflect.Type, use schemaUse) map[string]any {
	out := func(method string) reflect.Type {
		m, _ := t.MethodByName(method)
		return m.Type.Out(0)
	}
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"items":    g.of(out("Items"), use),
			"sources":  g.of(out("Sources"), useAnswer),
			"complete": g.of(out("Complete"), useAnswer),
			"feed":     g.of(out("Feed"), useAnswer),
		},
		"required": []string{"complete", "items", "sources"},
	}
}

// leavesOut reports whether a lean answer of t carries less than a full one.
func leavesOut(t reflect.Type, seen map[reflect.Type]bool) bool {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Array || t.Kind() == reflect.Map {
		t = t.Elem()
	}
	if isCollection(t) {
		return leavesOut(itemType(t), seen)
	}
	if t.Kind() != reflect.Struct || t == timeType || seen[t] {
		return false
	}
	seen[t] = true
	for _, f := range jsonFields(t) {
		if leanDropAnywhere[f.name] || (t == reflect.TypeFor[fleet.Session]() && leanDropItem[f.name]) {
			return true
		}
		if f.name != "labels" && leavesOut(f.t, seen) {
			return true
		}
	}
	return false
}

type jsonField struct {
	name     string
	t        reflect.Type
	optional bool
	quoted   bool
}

// jsonFields lists the fields encoding/json writes for a struct: tags, and the
// fields an embedded struct promotes, the outer one winning a shared name.
func jsonFields(t reflect.Type) []jsonField {
	var out []jsonField
	var embedded []reflect.Type
	seen := map[string]bool{}
	for i := range t.NumField() {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		// openapi:"-" is a field the service stores and never serves.
		if tag == "-" || f.Tag.Get("openapi") == "-" {
			continue
		}
		name, opts, _ := strings.Cut(tag, ",")
		if f.Anonymous && name == "" {
			ft := f.Type
			if ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Struct {
				embedded = append(embedded, ft)
				continue
			}
		}
		if !f.IsExported() {
			continue
		}
		if name == "" {
			name = f.Name
		}
		options := strings.Split(opts, ",")
		seen[name] = true
		out = append(out, jsonField{
			name:     name,
			t:        f.Type,
			optional: slices.Contains(options, "omitempty") || slices.Contains(options, "omitzero"),
			quoted:   slices.Contains(options, "string"),
		})
	}
	for _, e := range embedded {
		for _, f := range jsonFields(e) {
			if !seen[f.name] {
				seen[f.name] = true
				out = append(out, f)
			}
		}
	}
	return out
}

func (g *schemaGen) structSchema(t reflect.Type, use schemaUse) map[string]any {
	props := map[string]any{}
	required := []string{}
	always := reviewedShapes[t].always
	for _, f := range jsonFields(t) {
		if use == useLean && (leanDropAnywhere[f.name] || (t == reflect.TypeFor[fleet.Session]() && leanDropItem[f.name])) {
			continue
		}
		if f.quoted {
			return g.fail("%s.%s is written as a quoted string, which is not described here", t, f.name)
		}
		var s map[string]any
		if override := g.overrides[fieldKey{t, f.name}]; override != nil {
			s = override(use)
		} else {
			s = g.of(f.t, use)
		}
		forced := slices.Contains(always, f.name)
		switch k := f.t.Kind(); {
		case forced:
		case use == useInput:
			if k == reflect.Pointer {
				s = nullable(s)
			}
		case !f.optional && (k == reflect.Pointer || k == reflect.Slice || k == reflect.Map) && f.t != rawMessageType:
			s = nullable(s)
		}
		if instead, leaving := g.deprecated[fieldKey{t, f.name}]; leaving {
			s = deprecatedSchema(s, instead)
		}
		props[f.name] = s
		if forced || (use != useInput && !f.optional) {
			required = append(required, f.name)
		}
	}
	slices.Sort(required)
	out := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		out["required"] = required
	}
	return out
}
