package opencode

// The raw 2.x answers the compat check pins (muster #797). They are the answers
// as the runtime sends them, not as the 2.x seam translates them: a translator
// that reads a renamed field leaves it empty or drops the entry, and the 1.x
// shape of the result still holds. So each 2.x check holds the raw answer to the
// shapes here, by the 2.x path, and then the translated answer to the 1.x shape
// (compat_shape.go). As there, a shape is the subset the driver reads, and extra
// fields are ignored. compat_wire2_test.go ties each to the code that reads it.

// wire2Data is the `{data: ...}` envelope 2.x puts on most answers.
func wire2Data(n shapeNode) shapeNode { return objectShape(field("data", n)) }

var (
	boolShape = shapeNode{kind: kindBoolean}

	// shapeWire2Session is one session: POST /api/session and
	// GET /api/session/{id} (wire2SessionToWire1).
	shapeWire2Session = wire2Data(objectShape(
		field("id", strShape),
		field("title", strShape),
		optField("agent", strShape),
		optField("parentID", strShape),
		optField("permissions", arrayShape(anyObjShape)),
		field("time", objectShape(field("created", intShape), field("updated", intShape))),
		field("location", objectShape(field("directory", strShape))),
	))

	// shapeWire2Active is one value of GET /api/session/active's `data` map
	// (wire2ActiveToStatus).
	shapeWire2Active = objectShape(field("type", strShape))

	// The message list (wire2_message.go) is told apart by each entry's type, so
	// the entry and the content item are pinned per type. A type the driver
	// does not read carries only its name.
	shapeWire2Message   = objectShape(field("type", strShape))
	shapeWire2Messages  = wire2Data(arrayShape(shapeWire2Message))
	shapeWire2UserEntry = objectShape(
		field("id", strShape),
		field("text", strShape),
		field("time", objectShape(field("created", intShape))),
	)
	// The turn the check runs succeeds, so the fields the driver reads off a
	// finished assistant message are all required.
	shapeWire2AssistantEntry = objectShape(
		field("id", strShape),
		field("agent", strShape),
		field("model", objectShape(field("id", strShape), field("providerID", strShape), optField("variant", strShape))),
		field("time", objectShape(field("created", intShape), field("completed", intShape))),
		optField("error", objectShape(field("type", strShape), field("message", strShape))),
		optField("finish", strShape),
		field("cost", numShape),
		field("tokens", shapeTokens),
		field("content", arrayShape(objectShape(field("type", strShape)))),
	)
	shapeWire2Text     = objectShape(field("text", strShape))
	shapeWire2ToolItem = objectShape(
		field("id", strShape),
		field("name", strShape),
		field("state", objectShape(
			field("status", strShape),
			field("input", anyObjShape),
			field("content", arrayShape(objectShape(field("type", strShape), optField("text", strShape)))),
		)),
		field("time", objectShape(field("created", intShape), optField("completed", intShape))),
	)

	// shapeWire2PermissionList is GET /api/permission/request (wire2Permission).
	shapeWire2PermissionList = wire2Data(arrayShape(objectShape(
		field("id", strShape),
		field("sessionID", strShape),
		field("action", strShape),
		field("resources", arrayShape(strShape)),
	)))

	// shapeWire2AgentList is GET /api/agent (wire2AgentListRoute, wireAgent,
	// wire2CarriesMarker).
	shapeWire2AgentList = wire2Data(arrayShape(objectShape(
		field("id", strShape),
		field("name", strShape),
		optField("model", objectShape(field("id", strShape), field("providerID", strShape), optField("variant", strShape))),
		optField("permissions", arrayShape(objectShape(field("resource", strShape)))),
	)))

	// shapeWire2Config is GET /api/config, a bare array (wire2ConfigRoute); only
	// a "document" entry carries `info`.
	shapeWire2Config   = arrayShape(objectShape(field("type", strShape)))
	shapeWire2Document = objectShape(field("info", objectShape(
		optField("providers", anyObjShape),
		optField("policies", arrayShape(objectShape(
			field("action", strShape), field("effect", strShape), field("resource", strShape),
		))),
	)))

	// shapeWire2Providers and shapeWire2Models are GET /api/provider and
	// GET /api/model (readCatalogWire2).
	shapeWire2Providers = wire2Data(arrayShape(objectShape(field("id", strShape))))
	shapeWire2Models    = wire2Data(arrayShape(objectShape(
		field("id", strShape),
		field("providerID", strShape),
		optField("variants", arrayShape(objectShape(field("id", strShape), optField("settings", anyObjShape)))),
	)))

	// shapeWire2Frame is one frame of GET /api/event (wire2Event); a frame of one
	// of wire2TurnEvents names its session, and a step names its message.
	shapeWire2Frame     = objectShape(field("type", strShape), field("data", anyObjShape))
	shapeWire2TurnEvent = objectShape(field("data", objectShape(field("sessionID", strShape))))
	shapeWire2StepEvent = objectShape(field("data", objectShape(
		field("sessionID", strShape), field("assistantMessageID", strShape),
	)))
)

// wire2TurnEvents are the events a turn with one asked tool call must show: the
// driver reads busy, the message in progress, the ask and idle off them.
var wire2TurnEvents = []string{
	"session.execution.started",
	"session.step.started",
	"session.step.ended",
	"permission.asked",
	"session.execution.succeeded",
}
