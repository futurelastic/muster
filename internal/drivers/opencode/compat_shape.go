package opencode

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// muster #658: the shape half of `muster compat --opencode`.
//
// The opencode driver does not read a terminal; it reads JSON from the
// runtime's HTTP API, and none of that JSON is a published contract. The
// driver decodes it into a handful of wire structs (client.go, agents.go,
// catalog.go, permission.go, subscribe.go). A check therefore certifies the
// one thing it can: that the candidate still answers in the shape those wire
// structs decode. A field renamed or retyped on the wire leaves the struct
// zero, and this catches it by name and path before the fleet does.
//
// A pinned shape is not a copy of the wire struct — it is the SUBSET the driver
// reads, with the kinds the driver's own decode assumes. Extra fields the
// runtime adds are ignored: additive is not a break. A test ties each pinned
// shape to its wire struct by reflection (compat_shape_test.go), so the two
// cannot drift apart silently.

// shapeKind is the JSON kind a pinned shape expects.
type shapeKind string

const (
	kindObject  shapeKind = "object"
	kindArray   shapeKind = "array"
	kindString  shapeKind = "string"
	kindInteger shapeKind = "integer"
	kindNumber  shapeKind = "number"
	kindBoolean shapeKind = "boolean"
)

// shapeNode is the pinned shape of one JSON value. Fields is a slice, not a
// map, so the first mismatch a report names is deterministic rather than
// whichever key a map happened to yield first.
type shapeNode struct {
	kind   shapeKind
	fields []shapeField
	// elem is the element shape of an array, nil otherwise.
	elem *shapeNode
}

// shapeField is one named field of an object shape.
type shapeField struct {
	name string
	node shapeNode
	// optional means the field may be absent. Present-but-wrong-kind is still
	// a diff: a field the runtime still sends under this name must keep its
	// type.
	optional bool
}

func objectShape(fields ...shapeField) shapeNode {
	return shapeNode{kind: kindObject, fields: fields}
}

func arrayShape(elem shapeNode) shapeNode { return shapeNode{kind: kindArray, elem: &elem} }

func field(name string, n shapeNode) shapeField { return shapeField{name: name, node: n} }

func optField(name string, n shapeNode) shapeField {
	return shapeField{name: name, node: n, optional: true}
}

// The scalar shapes, shared so the pinned specs read as their wire structs do.
var (
	strShape    = shapeNode{kind: kindString}
	numShape    = shapeNode{kind: kindNumber}
	intShape    = shapeNode{kind: kindInteger}
	anyObjShape = objectShape() // an object whose fields the driver does not name
)

// shapeDiff is one mismatch between a pinned shape and what the runtime sent.
type shapeDiff struct {
	// Path names where the mismatch is, in the JSON's own terms:
	// "time.created", "providers[0].id".
	Path string
	Want string
	Got  string
}

func (d *shapeDiff) String() string {
	return fmt.Sprintf("%s: want %s, got %s", d.Path, d.Want, d.Got)
}

// pathOr names a path for a diff: the empty path is the value itself, so a
// top-level mismatch reads as "the response" rather than "the response.".
func pathOr(path string) string {
	if path == "" {
		return "the response"
	}
	return path
}

// childPath extends a path by one field or index, without a leading dot when
// the parent is the root — so a top-level field reads "time.created", not
// "the response.time.created".
func childPath(base, name string) string {
	if base == "" {
		return name
	}
	return base + "." + name
}

// validateShape walks v against n and returns the first diff, or nil.
func validateShape(n shapeNode, v any, path string) *shapeDiff {
	if n.kind == "" {
		return nil // anyJSONShape: the driver keeps this value raw, so any kind is fine
	}
	switch n.kind {
	case kindObject:
		m, ok := v.(map[string]any)
		if !ok {
			return &shapeDiff{Path: pathOr(path), Want: "object", Got: jsonKind(v)}
		}
		for _, f := range n.fields {
			fv, present := m[f.name]
			if !present {
				if f.optional {
					continue
				}
				return &shapeDiff{Path: childPath(path, f.name), Want: string(f.node.kind), Got: "absent"}
			}
			if d := validateShape(f.node, fv, childPath(path, f.name)); d != nil {
				return d
			}
		}
		return nil
	case kindArray:
		a, ok := v.([]any)
		if !ok {
			return &shapeDiff{Path: pathOr(path), Want: "array", Got: jsonKind(v)}
		}
		for i, e := range a {
			if d := validateShape(*n.elem, e, fmt.Sprintf("%s[%d]", pathOr(path), i)); d != nil {
				return d
			}
		}
		return nil
	case kindString:
		if _, ok := v.(string); !ok {
			return &shapeDiff{Path: pathOr(path), Want: "string", Got: jsonKind(v)}
		}
		return nil
	case kindInteger:
		n, ok := v.(json.Number)
		if !ok || !isIntegerNumber(n) {
			return &shapeDiff{Path: pathOr(path), Want: "integer", Got: jsonKind(v)}
		}
		return nil
	case kindNumber:
		if _, ok := v.(json.Number); !ok {
			return &shapeDiff{Path: pathOr(path), Want: "number", Got: jsonKind(v)}
		}
		return nil
	case kindBoolean:
		if _, ok := v.(bool); !ok {
			return &shapeDiff{Path: pathOr(path), Want: "boolean", Got: jsonKind(v)}
		}
		return nil
	}
	return nil
}

// decodeShapeJSON decodes raw into the generic JSON model the shape walker
// reads, with numbers kept as json.Number so an integer can be told from a
// float.
func decodeShapeJSON(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

// isIntegerNumber reports whether a JSON number was written without a fraction
// or exponent, which is what the wire structs' int64 fields assume.
func isIntegerNumber(n json.Number) bool {
	return !strings.ContainsAny(n.String(), ".eE")
}

// jsonKind names the JSON kind of a decoded value, for a diff's "got" half.
func jsonKind(v any) string {
	switch t := v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case string:
		return "string"
	case json.Number:
		if isIntegerNumber(t) {
			return "integer"
		}
		return "number"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	}
	return fmt.Sprintf("%T", v)
}

// The pinned shapes. Each mirrors the subset of a wire struct the driver
// decodes; compat_shape_test.go holds them to those structs by reflection.

var (
	// shapeSession is wireSession (client.go): GET /session/{id} and the create
	// response. parentID is absent on a top-level session; the runtime may not
	// name the agent on a session that runs the default one. permissions is
	// absent on 1.x and on a session the runtime gives no rules (muster #697), and
	// each entry is an object the driver carries through without naming its
	// members.
	shapeSession = objectShape(
		field("id", strShape),
		field("directory", strShape),
		field("title", strShape),
		optField("agent", strShape),
		optField("parentID", strShape),
		optField("permissions", arrayShape(anyObjShape)),
		field("time", objectShape(
			field("created", intShape),
			field("updated", intShape),
		)),
	)

	// shapeStatus is wireStatus (client.go): one value of GET /session/status's
	// map. The idle arm is never present (absence means idle), so only the
	// fields the busy and retry arms carry are pinned, and each is optional.
	shapeStatus = objectShape(
		field("type", strShape),
		optField("attempt", intShape),
		optField("message", strShape),
		optField("next", intShape),
	)

	// shapeTokens is wireTokens (client.go): the token breakdown on an assistant
	// message and on a step-finish part. reasoning is absent on some messages.
	shapeTokens = objectShape(
		field("input", intShape),
		field("output", intShape),
		optField("reasoning", intShape),
		field("cache", objectShape(
			field("read", intShape),
			field("write", intShape),
		)),
	)

	// shapeMessageInfo is wireMessageInfo (client.go). error is absent on a
	// message that did not fail; finish (how the model stopped, muster #1015) is
	// absent on a message the runtime did not finish; providerID/modelID/agent are
	// absent on a user message; variant (the reasoning effort a turn ran with,
	// muster #657) is absent on a message that ran with none; cost and tokens are
	// absent on a message that spent nothing.
	shapeMessageInfo = objectShape(
		field("id", strShape),
		field("role", strShape),
		optField("parentID", strShape),
		field("time", objectShape(
			field("created", intShape),
			optField("completed", intShape),
		)),
		optField("error", anyObjShape),
		optField("finish", strShape),
		optField("providerID", strShape),
		optField("modelID", strShape),
		optField("agent", strShape),
		optField("variant", strShape),
		optField("cost", numShape),
		optField("tokens", shapeTokens),
	)

	// shapePart is wirePart (client.go): every part carries a type; only a
	// step-finish part carries cost and tokens.
	shapePart = objectShape(
		field("type", strShape),
		optField("cost", numShape),
		optField("tokens", shapeTokens),
	)

	// shapeMessageList is the wireMessage array (client.go):
	// GET /session/{id}/message.
	shapeMessageList = arrayShape(objectShape(
		field("info", shapeMessageInfo),
		optField("parts", arrayShape(shapePart)),
	))

	// shapePermissionList is the wirePermissionAsk array (permission.go):
	// GET /permission.
	shapePermissionList = arrayShape(objectShape(
		field("id", strShape),
		field("sessionID", strShape),
		field("permission", strShape),
		field("patterns", arrayShape(strShape)),
	))

	// shapeAgentList is the wireAgent array (agents.go): GET /agent. id is absent
	// on a 1.x listing, which names only name; an agent that pins no model is
	// listed without the key. permissions is absent on 1.x and carries the agent's
	// resolved rule list on 2.x (muster #697), each entry an object the driver
	// carries through without naming its members.
	shapeAgentList = arrayShape(objectShape(
		optField("id", strShape),
		field("name", strShape),
		optField("model", objectShape(
			field("providerID", strShape),
			field("modelID", strShape),
		)),
		optField("permissions", arrayShape(anyObjShape)),
	))

	// shapeProviders is wireProviders (catalog.go): GET /config/providers. A
	// provider's models is an object keyed by model id, and the driver reads
	// only a few named fields inside each entry (name, variants, capabilities, limit),
	// so the object as a whole is not pinned.
	shapeProviders = objectShape(
		field("providers", arrayShape(objectShape(
			field("id", strShape),
			field("models", anyObjShape),
		))),
		field("default", anyObjShape),
	)

	// shapeConfig is wireConfig (catalog.go): GET /config. The runtime sends an
	// object; it names a model only when one is configured.
	shapeConfig = objectShape(
		optField("model", strShape),
	)

	// shapeEvent is busEvent (subscribe.go): one frame of GET /event. The
	// driver keeps properties raw, so any object is accepted.
	shapeEvent = objectShape(
		field("type", strShape),
		field("properties", anyObjShape),
	)
)
