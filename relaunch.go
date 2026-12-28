package fleet

// The paced relaunch (muster #714): closing and resuming every session of one
// runtime, a few at a time, as one run the service owns.
//
//	POST   /v1/runtimes/{runtime}/relaunch       starts a run (202)
//	GET    /v1/runtimes/{runtime}/relaunch/{id}  reads it
//	DELETE /v1/runtimes/{runtime}/relaunch/{id}  cancels what is not closed yet
//
// A run names no machine: it covers the sessions of the machine that answers,
// and is never relayed to a peer.

// RelaunchWhen says what a run does with a session that is busy when its turn
// comes.
type RelaunchWhen string

const (
	// RelaunchNow leaves a busy session alone and records why. The default.
	RelaunchNow RelaunchWhen = "now"
	// RelaunchAtIdle waits for it to become idle, until the run expires.
	RelaunchAtIdle RelaunchWhen = "at-idle"
)

// RelaunchRequest is the body of POST /v1/runtimes/{runtime}/relaunch. Every
// field is optional. An unknown field is refused; a pacing knob outside its range
// is replaced by its default and reported in the run's warnings.
type RelaunchRequest struct {
	// Sessions are the ids to relaunch; absent means every session of the
	// runtime.
	Sessions []string `json:"sessions,omitempty"`
	// Exclude are ids to leave alone.
	Exclude []string `json:"exclude,omitempty"`
	// When is RelaunchNow (the default) or RelaunchAtIdle.
	When RelaunchWhen `json:"when,omitempty"`
	// AssumeOrdinaryLaunch starts a session whose launch is not recorded as an
	// ordinary create would. It stands in only for what is not recorded: a
	// session known to have had a caller environment or an agent definition is
	// still skipped.
	AssumeOrdinaryLaunch bool `json:"assumeOrdinaryLaunch,omitempty"`
	// IgnoreOpenTasks closes a session whatever background work it has open
	// (SessionState.OpenTasks), and whether or not that is known: the work is
	// lost with the close. Without it such a session is left, with the reason
	// RelaunchOpenTasks or RelaunchOpenTasksUnknown (muster #973).
	IgnoreOpenTasks bool `json:"ignoreOpenTasks,omitempty"`
	// Env is the caller environment of a session, by session id. Values are held
	// in memory for the run only and are never written to disk.
	Env map[string]map[string]string `json:"env,omitempty"`

	FirstBatch      *int `json:"firstBatch,omitempty"`
	BatchStep       *int `json:"batchStep,omitempty"`
	MaxBatch        *int `json:"maxBatch,omitempty"`
	GapSeconds      *int `json:"gapSeconds,omitempty"`
	MaxGapSeconds   *int `json:"maxGapSeconds,omitempty"`
	RetryLimit      *int `json:"retryLimit,omitempty"`
	RetryGapSeconds *int `json:"retryGapSeconds,omitempty"`
	StopAfter       *int `json:"stopAfter,omitempty"`
	ExpiresInHours  *int `json:"expiresInHours,omitempty"`
}

// RelaunchKnobs are the pacing values a run is using.
type RelaunchKnobs struct {
	FirstBatch      int `json:"firstBatch"`
	BatchStep       int `json:"batchStep"`
	MaxBatch        int `json:"maxBatch"`
	GapSeconds      int `json:"gapSeconds"`
	MaxGapSeconds   int `json:"maxGapSeconds"`
	RetryLimit      int `json:"retryLimit"`
	RetryGapSeconds int `json:"retryGapSeconds"`
	StopAfter       int `json:"stopAfter"`
	ExpiresInHours  int `json:"expiresInHours"`
}

// RelaunchStatus is where a run is.
type RelaunchStatus string

const (
	RelaunchRunning              RelaunchStatus = "running"
	RelaunchFinished             RelaunchStatus = "finished"
	RelaunchFinishedWithFailures RelaunchStatus = "finished-with-failures"
	// RelaunchStopped: too many sessions in a row ended held or failed, so
	// nothing more was closed.
	RelaunchStopped   RelaunchStatus = "stopped"
	RelaunchCancelled RelaunchStatus = "cancelled"
	RelaunchExpired   RelaunchStatus = "expired"
)

// RelaunchRowState is where one session of a run is.
type RelaunchRowState string

const (
	RelaunchRowWaiting  RelaunchRowState = "waiting"
	RelaunchRowClosing  RelaunchRowState = "closing"
	RelaunchRowCreating RelaunchRowState = "creating"
	RelaunchRowSettling RelaunchRowState = "settling"
	// RelaunchRowResumed: the session is running again and was read in a normal
	// state.
	RelaunchRowResumed RelaunchRowState = "resumed"
	// RelaunchRowHeld: it is running again and stands at a prompt that needs a
	// person.
	RelaunchRowHeld    RelaunchRowState = "held"
	RelaunchRowFailed  RelaunchRowState = "failed"
	RelaunchRowSkipped RelaunchRowState = "skipped"
)

// Why a row is skipped, held or failed. A row still waiting carries one only
// while its background tasks keep it from being closed (muster #973).
const (
	RelaunchLaunchUnrecorded    = "launch-unrecorded"
	RelaunchCallerEnvironment   = "caller-environment"
	RelaunchAgentSpec           = "agent-spec"
	RelaunchEnvironmentMismatch = "environment-mismatch"
	RelaunchEnvironmentLost     = "environment-lost"
	RelaunchCreateRefused       = "create-refused"
	RelaunchRuntimeUnavailable  = "runtime-unavailable"
	RelaunchFolderUnusable      = "folder-unusable"
	RelaunchFileUnreadable      = "file-unreadable"
	RelaunchConversationUnknown = "conversation-unknown"
	RelaunchConversationEmpty   = "conversation-empty"
	RelaunchConversationLive    = "conversation-live"
	RelaunchSandboxLost         = "sandbox-lost"
	RelaunchMarkerEnvironment   = "marker-environment"
	RelaunchModeUnknown         = "permission-mode-unknown"
	RelaunchWorking             = "working"
	RelaunchStateUnread         = "state-unread"
	RelaunchUnsentInput         = "unsent-input"
	RelaunchPrompt              = "prompt"
	RelaunchInputPending        = "input-pending"
	RelaunchSessionGone         = "session-gone"
	RelaunchSessionReplaced     = "session-replaced"
	RelaunchCloseRefused        = "close-refused"
	RelaunchCancelledRow        = "cancelled"
	RelaunchExpiredRow          = "expired"
	RelaunchRunStopped          = "run-stopped"
	RelaunchCreateFailed        = "create-failed"
	RelaunchNameTaken           = "name-taken"
	RelaunchNotResumed          = "conversation-not-resumed"
	RelaunchUnconfirmed         = "unconfirmed"
	RelaunchExited              = "exited"
	RelaunchStartupMenu         = "startup-menu"
	// RelaunchOpenTasks: background work the session started is still open, and
	// a close would lose it (muster #973).
	RelaunchOpenTasks = "open-tasks"
	// RelaunchOpenTasksUnknown: the runtime tells open tasks, and what this
	// session has open could not be told.
	RelaunchOpenTasksUnknown = "open-tasks-unknown"
)

// RelaunchPace is the pace in force now.
type RelaunchPace struct {
	// Batch is how many sessions the next batch may close.
	Batch int `json:"batch"`
	// GapSeconds is the least time between one batch's last launch and the next.
	GapSeconds int `json:"gapSeconds"`
	// Latched is true once a launched session showed the runtime's startup menu:
	// the batch stays at its first size and the gap only grows.
	Latched bool `json:"latched"`
}

// RelaunchCounts counts the rows of a run.
type RelaunchCounts struct {
	Total    int `json:"total"`
	Waiting  int `json:"waiting"`
	InFlight int `json:"inFlight"`
	Resumed  int `json:"resumed"`
	Held     int `json:"held"`
	Failed   int `json:"failed"`
	Skipped  int `json:"skipped"`
	// Lost counts sessions this run closed that are not running: create-failed,
	// environment-lost, exited, sandbox-lost, marker-environment.
	Lost int `json:"lost"`
}

// RelaunchRow is one session of a run.
type RelaunchRow struct {
	// Session is the session's id; a rename during the run moves it.
	Session string `json:"session"`
	// NewSession is the id of the session that was started again. It equals
	// Session except when the name could not be kept.
	NewSession string           `json:"newSession,omitempty"`
	State      RelaunchRowState `json:"state"`
	Reason     string           `json:"reason,omitempty"`
	// Error is the last error text behind Reason.
	Error string `json:"error,omitempty"`
	// Closed is true once the run has closed the old session.
	Closed         bool       `json:"closed,omitempty"`
	ConversationId string     `json:"conversationId,omitempty"`
	PromptKind     PromptKind `json:"promptKind,omitempty"`
}

// RelaunchRun is what the three routes answer.
type RelaunchRun struct {
	ID        string         `json:"id"`
	Runtime   RuntimeId      `json:"runtime"`
	Status    RelaunchStatus `json:"status"`
	When      RelaunchWhen   `json:"when"`
	CreatedAt Timestamp      `json:"createdAt"`
	ExpiresAt Timestamp      `json:"expiresAt"`
	// FinishedAt is set once every row has ended.
	FinishedAt *Timestamp     `json:"finishedAt,omitempty"`
	Pace       RelaunchPace   `json:"pace"`
	Knobs      RelaunchKnobs  `json:"knobs"`
	Counts     RelaunchCounts `json:"counts"`
	Sessions   []RelaunchRow  `json:"sessions"`
	Warnings   []string       `json:"warnings,omitempty"`
}
