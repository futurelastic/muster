package fleet

// Resuming the sessions a usage limit cut off (muster #623): one run per
// credential, one session first, the rest only after that one has answered.
//
//	POST /v1/runtimes/{runtime}/quota/resume   starts a run now (202)
//
// A run names no machine: it covers the sessions of the machine that answers,
// and is never relayed to a peer. GET /v1/health reports the runs.

// QuotaResumeMode says whether the service starts a resume by itself.
type QuotaResumeMode string

const (
	// QuotaResumeOff: only a person's call starts a run. The default.
	QuotaResumeOff QuotaResumeMode = "off"
	// QuotaResumeOn: a run also starts once a block reads reset_due.
	QuotaResumeOn QuotaResumeMode = "on"
)

// DefaultQuotaResumeText is what a resumed session is sent when the machine's
// settings name no text of their own.
const DefaultQuotaResumeText = "The usage limit has reset. Continue where you stopped, or reply done if nothing is left."

// QuotaResumeRequest is the body of POST /v1/runtimes/{runtime}/quota/resume.
// It may be empty; an unknown field is refused.
type QuotaResumeRequest struct {
	// Credential limits the run to one credential's sessions.
	Credential string `json:"credential,omitempty"`
}

// QuotaResumeTrigger says who started a run.
type QuotaResumeTrigger string

const (
	QuotaResumeAuto   QuotaResumeTrigger = "auto"
	QuotaResumeManual QuotaResumeTrigger = "manual"
)

// QuotaResumePhase is where a run is.
type QuotaResumePhase string

const (
	// QuotaResumeProbing: one session has been asked, or is about to be, and
	// no other is sent to until it has answered.
	QuotaResumeProbing QuotaResumePhase = "probing"
	// QuotaResumeResuming: the probe was answered; the others follow, paced.
	QuotaResumeResuming QuotaResumePhase = "resuming"
	// QuotaResumeDone: the run is over. Reason says why.
	QuotaResumeDone QuotaResumePhase = "done"
)

// Why a run is over.
const (
	QuotaResumeCompleted        = "completed"
	QuotaResumeProbeRefused     = "probe_refused" // the probe met the limit again
	QuotaResumeRefused          = "refused"       // a later session, or the account, did
	QuotaResumeProbeTimeout     = "probe_timeout" // no verdict in time
	QuotaResumeStillBlocked     = "still_blocked" // the probe answered and the block did not clear
	QuotaResumeNothingSent      = "nothing_sent"  // no candidate could be sent to
	QuotaResumeNothingEligible  = "nothing_eligible"
	QuotaResumeCredentialFailed = "credential_refused"
	QuotaResumeSettingOff       = "setting_off" // an automatic run, and the setting is off now
)

// What became of one session a run sent to.
const (
	// QuotaSessionSent: the text was written and nothing has been recorded
	// since.
	QuotaSessionSent = "sent"
	// QuotaSessionResumed: the session's record shows an answer.
	QuotaSessionResumed = "resumed"
	// QuotaSessionRefused: the session's record shows the limit again.
	QuotaSessionRefused = "refused"
	// QuotaSessionAccountDialog: it stands on the "conversation belongs to
	// another account" dialog, which a resume never answers. A machine set to
	// accountChanged: "continue" answers it on its own (muster #735).
	QuotaSessionAccountDialog = "account_changed_dialog"
)

// Why a session was not sent to.
const (
	QuotaSkipPrompt        = "prompt"
	QuotaSkipWorking       = "working"
	QuotaSkipUnsentInput   = "unsent_input"
	QuotaSkipNotWaiting    = "not_waiting" // it does not read quota_blocked
	QuotaSkipHold          = "hold"        // a send is already waiting for it
	QuotaSkipDone          = "done"        // it carries the done label
	QuotaSkipRelaunching   = "relaunching"
	QuotaSkipStateUnread   = "state_unread"
	QuotaSkipAlready       = "already_resumed" // once for one refusal
	QuotaSkipClaimFailed   = "claim_failed"
	QuotaSkipNotAccepted   = "not_accepted" // the send was refused; nothing was written
	QuotaSkipStalled       = "stalled"
	QuotaSkipNotReady      = "not_ready"
	QuotaSkipEnded         = "ended"
	QuotaSkipNotOldEnough  = "not_eligible"
	QuotaSkipStateNotSaved = "state_not_saved"
)

// QuotaResumeSkip is one session a run did not send to.
type QuotaResumeSkip struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

// QuotaResumeSession is one session a run sent to.
type QuotaResumeSession struct {
	ID    string `json:"id"`
	State string `json:"state"`
	// Role is "probe" for the first session asked, "paced" for the rest.
	Role    string    `json:"role"`
	Outcome Outcome   `json:"outcome,omitempty"`
	At      Timestamp `json:"at"`
}

// QuotaResumeRun is one run over one credential's cut-off sessions.
type QuotaResumeRun struct {
	ID         string             `json:"id,omitempty"`
	Runtime    RuntimeId          `json:"runtime"`
	Credential string             `json:"credential"`
	Trigger    QuotaResumeTrigger `json:"trigger"`
	Phase      QuotaResumePhase   `json:"phase"`
	// Reason says why a done run is over.
	Reason    string     `json:"reason,omitempty"`
	StartedAt Timestamp  `json:"startedAt"`
	EndedAt   *Timestamp `json:"endedAt,omitempty"`
	// Eligible is how many sessions could be sent to when the run started.
	Eligible int                  `json:"eligible"`
	Skipped  []QuotaResumeSkip    `json:"skipped"`
	Sessions []QuotaResumeSession `json:"sessions"`
	// Joined is true when the call found this run already going and started
	// none.
	Joined bool `json:"joined,omitempty"`
}

// QuotaResumeStarted is what the POST route answers.
type QuotaResumeStarted struct {
	Runs []QuotaResumeRun `json:"runs"`
}

// QuotaResumeHealth is the `quotaResume` block of GET /v1/health: whether this
// service resumes by itself, and its latest run per credential, so another
// scheduler can see that the resume is taken care of here.
type QuotaResumeHealth struct {
	Mode QuotaResumeMode  `json:"mode"`
	Runs []QuotaResumeRun `json:"runs"`
}

// SessionResumedPayload is session.resumed's payload: one per send of a resume
// that wrote, or may have written. It never carries the text.
type SessionResumedPayload struct {
	Ref        SessionRef `json:"ref"`
	StartedAt  *Timestamp `json:"startedAt,omitempty"`
	Credential string     `json:"credential"`
	// CutOffAt is the refusal this send answers.
	CutOffAt Timestamp          `json:"cutOffAt"`
	RunID    string             `json:"runId"`
	Role     string             `json:"role"`
	Trigger  QuotaResumeTrigger `json:"trigger"`
	Outcome  Outcome            `json:"outcome"`
}
