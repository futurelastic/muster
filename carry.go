package fleet

import (
	"bytes"
	"encoding/json"
)

// CarriedLaunch is what a create took from the conversation it resumed, in
// place of what the request left unsaid (muster #256).
//
// # Why the service carries it
//
// A session restarted through `resume` is a new process: it launches in the
// runtime's ordinary mode unless the create says otherwise. A caller that
// starts sessions unattended in bypass mode so they never stall on a prompt
// nobody is there to answer would have to remember to say so again on every
// relaunch — and every client that relaunches (a recovery tool, a dashboard's
// rescue path) would have to remember it separately. The one party that saw
// both the old session and the new one is this service, so it carries the
// launch posture across the resume itself and says what it carried.
//
// # What is carried, and what never is
//
// PermissionMode is carried when the conversation's previous session last
// reported a mode other than the ordinary one and the runtime this create
// resolves to accepts it (DriverCapabilities.CreatePermissionModes, #329) — so
// accept-edits, plan, auto and bypass all travel; the ordinary mode is what an
// absent permissionMode already means, so nothing is carried for it. A mode
// that lets the agent do more unattended than a plain create still needs the
// `send` grant to carry: without it bypass is refused (never downgraded) and
// accept-edits and auto are simply not carried. Settings are the launch-time settings the previous session was
// created with (#247/#254); outside bypass only the allow-listed keys travel.
// Consents are never carried: a consent answers one boot question on one
// session, and a standing one would be exactly the permission it refuses to be.
//
// IsolateConfiguration is carried when the previous session was launched with
// only the configuration its create named (muster #392) and this request names no
// posture configuration: a resume that came back loading the account's own
// settings and tool servers would be exactly the leak the field exists to end. It
// only narrows, so it needs no grant. A resume that wants the account's
// configuration back says `posture.configuration: "inherit"`.
//
// An explicit permissionMode in the request wins over the carried mode, and an
// explicit settings object wins over carried settings; a field the request named
// is never reported here.
//
// An empty CarriedLaunch is never sent: the field is nil instead.
type CarriedLaunch struct {
	// PermissionMode is the mode this create launched in because the
	// conversation's previous session ran in it. Empty when no mode was carried.
	PermissionMode string `json:"permissionMode,omitempty"`

	// Settings is the launch-time settings object this create was given
	// because the conversation's previous session carried it, as the compact
	// JSON the driver put on argv. Empty when no settings were carried.
	Settings json.RawMessage `json:"settings,omitempty"`

	// IsolateConfiguration is true when this create launched with only the
	// configuration it named because the conversation's previous session did
	// (muster #392).
	IsolateConfiguration bool `json:"isolateConfiguration,omitempty"`

	// Account is the account this create runs on because the conversation's
	// previous session did (muster #795). Empty when none was carried.
	Account string `json:"account,omitempty"`
}

// Empty reports whether nothing was carried.
func (c CarriedLaunch) Empty() bool {
	return c.PermissionMode == "" && len(c.Settings) == 0 && !c.IsolateConfiguration && c.Account == ""
}

// LaunchSettingsAllowedOutsideBypass returns the part of a settings object a
// session that is NOT in bypass mode may carry: the top-level keys on the
// allow-list ValidateLaunchSettings enforces (#254). Nil when raw is absent,
// not an object, or holds none of them.
//
// It exists for the one place a settings object outlives the mode it was valid
// under: a conversation whose previous session ran in bypass, resumed with an
// explicit non-bypass mode. The bypass-only keys stop travelling with the
// mode; the allow-listed ones keep the session's argv as it was.
func LaunchSettingsAllowedOutsideBypass(raw json.RawMessage) json.RawMessage {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(bytes.TrimSpace(raw), &obj); err != nil || obj == nil {
		return nil
	}
	kept := map[string]json.RawMessage{}
	for k, v := range obj {
		if launchSettingsOutsideBypass[k] {
			kept[k] = v
		}
	}
	if len(kept) == 0 {
		return nil
	}
	out, err := json.Marshal(kept)
	if err != nil {
		return nil
	}
	return out
}
