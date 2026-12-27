package fleet

// Background tasks a session started and has not yet heard back from (muster #963).

// OpenTaskKind says what sort of work an OpenTask is. A string type with no
// strict decoder on purpose: a peer may send a kind this build does not know, and
// refusing it would fail the whole session read.
type OpenTaskKind string

const (
	// OpenTaskMCP is a call to an MCP server's tool that the runtime moved to the
	// background.
	OpenTaskMCP OpenTaskKind = "mcp"
	// OpenTaskShell is a shell command left running in the background, a monitor
	// included. It may never end: a development server does not.
	OpenTaskShell OpenTaskKind = "shell"
	// OpenTaskAgent is a delegated agent, or another run of the runtime's own,
	// working in the background.
	OpenTaskAgent OpenTaskKind = "agent"
)

// OpenTask is one background task the runtime recorded starting and has not yet
// recorded ending. It names the work and never carries it: no arguments, results
// or message text.
type OpenTask struct {
	// ID is the runtime's own id for the task.
	ID   string       `json:"id"`
	Kind OpenTaskKind `json:"kind"`
	// Tool is the name of the tool that started it, as the runtime names it.
	Tool string `json:"tool"`
	// Since is when the runtime recorded it as started in, or moved to, the
	// background.
	Since Timestamp `json:"since"`
}
