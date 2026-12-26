package service

import (
	"net/http"

	fleet "github.com/futurelastic/muster"
)

// permissionModeDefaultRequest is the explicit value of a create's
// `permissionMode` that asks for the runtime's ordinary launch mode (muster
// #256).
//
// An absent permissionMode used to be the only way to say that, which was
// enough until a resume could carry a mode forward: with the carry, "absent"
// means "whatever the conversation last ran in", and a caller that wants the
// ordinary mode for a conversation that last ran in bypass needs a way to say
// so that is not silence. It asks for nothing beyond starting a session, so it
// does not need the `send` grant. It reaches a driver as itself (#329), and a
// launch record stores it as the absence of a mode, which is what it is.
const permissionModeDefaultRequest = string(fleet.PermissionModeDefault)

// resumeLaunch is what handleCreateSession records about a create it carried
// for, and answers with.
type resumeLaunch struct {
	// carried is what the response reports. Nil when nothing was carried.
	carried *fleet.CarriedLaunch
	// facts is what a later resume of this conversation will read.
	facts *launchFacts
}

// carryResumeLaunch applies muster #256 to a create this machine is serving.
//
// When the body resumes a conversation and does not name a permissionMode, the
// conversation's previous session's last-reported mode is carried — but only
// `bypass`, the one mode a create can ask for (see fleet.CarriedLaunch). When
// it does not carry `settings`, the previous launch's are. An explicit value in
// the request always wins and is never reported as carried. Both are rewritten
// into body, so everything downstream — validation, the driver, the launch
// record — sees one request.
//
// # The authority
//
// Carrying a mode that lets the agent do more unattended than a plain create
// (acceptEdits, auto, bypass), or a settings object, is the same widening a
// create asks for explicitly, and it needs the same `send` grant
// (createNeedsSend). A carried plan needs none, as a create naming it needs
// none. A recorded mode the resolved runtime does not accept at create is not
// carried (carriesMode), and neither is acceptEdits or auto for a caller
// without the grant: that resume starts as it always did instead of being
// refused (only bypass is refused, below). The grant is read from two places: the caller, or the
// original launch — recorded when it was made, only if it was made by a
// principal holding `send`. A bypass session this service did not launch has no
// such record, so only a caller holding `send` may carry it forward.
//
// A caller that may not is REFUSED, not silently downgraded: a resume that came
// back in the ordinary mode is the failure this exists to end, and a refusal
// names the way out (`permissionMode: "default"`).
func (s *Service) carryResumeLaunch(r *http.Request, machine fleet.MachineId, rt fleet.RuntimeId, caps fleet.DriverCapabilities, body *createSessionBody) (resumeLaunch, *fleet.Error) {
	createModes := caps.CreatePermissionModes
	callerSend := true
	if p, ok := principalOf(r); ok {
		callerSend = p.Allows(GrantSend)
	}

	var rec launchRecord
	var found bool
	if body.Resume != "" {
		rec, found = s.history.launchFor(rt, body.Resume)
	}

	var carried fleet.CarriedLaunch
	// muster #795: a resume starts on the account the conversation ran on, and on
	// no other. One that ran on none stays on none: a default chosen since does
	// not move it. Choosing among this machine's accounts needs no grant.
	if found {
		switch {
		case rec.Account == "":
			body.keepUnboundAccount = body.Account == ""
		case body.Account == "":
			body.Account = rec.Account
			carried.Account = rec.Account
		case body.Account != rec.Account:
			return resumeLaunch{}, &fleet.Error{
				Kind: fleet.ErrorConflict, Reason: fleet.ReasonAccountBound, Machine: machine,
				Message: "resuming this conversation names another account than the one its session ran on, and a " +
					"session keeps its account (#795): leave account out to resume on it",
			}
		}
	}
	sendAuth := callerSend
	if found {
		sendAuth = callerSend || rec.SendAuth
		if body.PermissionMode == "" && carriesMode(rec.Mode, createModes) {
			switch {
			case !fleet.PermissionModeNeedsSend(rec.Mode) || sendAuth:
				body.PermissionMode = rec.Mode
				carried.PermissionMode = rec.Mode
			case rec.Mode == fleet.PermissionModeBypass:
				// Bypass is the mode #256 exists for: a resume that came back
				// asking is the failure, so it is refused, never downgraded.
				return resumeLaunch{}, carryRefusal(machine, "permissionMode \""+rec.Mode+"\"")
			default:
				// acceptEdits and auto are also what a bare launch can land in
				// on a runtime configured that way, and a conversation's
				// recorded mode is what it last READ, not what anyone asked
				// for. A caller without the grant resumes as it always did —
				// nothing carried — rather than being refused a resume that
				// worked before (#329).
			}
		}
		if !hasSettings(body) && len(rec.Settings) > 0 {
			st := rec.Settings
			if body.PermissionMode != fleet.PermissionModeBypass {
				st = fleet.LaunchSettingsAllowedOutsideBypass(st)
			}
			if len(st) > 0 {
				if !sendAuth {
					return resumeLaunch{}, carryRefusal(machine, "settings")
				}
				body.Settings = st
				carried.Settings = st
			}
		}
	}

	// muster #392: a conversation launched with only the configuration its create
	// named resumes the same way unless the request says otherwise, in words: a
	// posture configuration of "inherit". Silence is not that — it is the case
	// this carry exists for. Narrowing needs no grant. A runtime that cannot give
	// the guarantee refuses (never a silent resume that loads the account's own
	// settings and tool servers), and the refusal names the way out.
	if found && rec.IsolateConfiguration && !body.IsolateConfiguration &&
		(body.Posture == nil || body.Posture.Configuration == "") {
		if !caps.IsolatesConfiguration {
			return resumeLaunch{}, &fleet.Error{
				Kind:   fleet.ErrorUnsupported,
				Reason: fleet.ReasonPostureUnenforceable,
				Message: "resuming this conversation would carry forward a session that loaded only the configuration its create named, " +
					"and this runtime cannot do that (#392): refusing rather than resume it with the account's own settings and tool servers; " +
					"send posture.configuration \"" + string(fleet.ConfigurationInherit) + "\" to resume it with them",
				Machine: machine,
			}
		}
		body.IsolateConfiguration = true
		carried.IsolateConfiguration = true
	}

	out := resumeLaunch{}
	if !carried.Empty() {
		out.carried = &carried
	}
	// What this launch gave the session, for the next resume. The explicit
	// "default" is the ordinary mode, which is recorded as the absence of one.
	mode := body.PermissionMode
	if mode == permissionModeDefaultRequest {
		mode = ""
	}
	launch := &launchFacts{
		Mode:         mode,
		Settings:     compactSettings(body),
		SendAuth:     (fleet.PermissionModeNeedsSend(mode) || hasSettings(body)) && sendAuth,
		Conversation: firstNonEmpty(body.Resume, body.ConversationId),
		// What this launch gave the session in configuration, for the next resume (#392).
		IsolateConfiguration: body.IsolateConfiguration,
		// How this create launched the session, for a relaunch that starts it the
		// same way (#713). The machine's sandbox and package-cache policies have
		// already run by the time this is called (http.go), so the sandbox is
		// read from the create's own capture on r when #714 has put one there,
		// and from the four-row table in launchrecipe.go when it has not.
		Recipe: s.buildRecipe(r, rt, body),
	}
	out.facts = launch
	return out, nil
}

// carriesMode reports whether a conversation's recorded mode is launched again
// on a resume that names none: any mode other than the ordinary one (which is
// what an absent value already means) that the resolved runtime accepts at
// create. A mode the runtime does not list is not carried — it would be refused
// at launch, and a resume that failed for a mode nobody asked for this time is
// worse than one that starts ordinary (muster #329).
func carriesMode(mode string, createModes []string) bool {
	if mode == "" || mode == permissionModeDefaultRequest {
		return false
	}
	for _, m := range createModes {
		if m == mode {
			return true
		}
	}
	return false
}

func carryRefusal(machine fleet.MachineId, what string) *fleet.Error {
	return &fleet.Error{
		Kind: fleet.ErrorUnauthorized,
		Message: "resuming this conversation would carry " + what + " forward from its previous session, " +
			"which this service did not launch through a principal holding the " + string(GrantSend) +
			" grant, and this principal does not hold it either (§6, #256): send the grant, or ask for the " +
			"ordinary mode explicitly with permissionMode \"" + permissionModeDefaultRequest + "\"",
		Machine: machine,
	}
}

func hasSettings(body *createSessionBody) bool {
	return len(compactSettings(body)) > 0
}

// compactSettings is the body's settings as stored on a launch record: empty
// for an absent field or the JSON literal null, which createNeedsSend and
// ValidateLaunchSettings already read as absent.
func compactSettings(body *createSessionBody) []byte {
	out, err := fleet.ValidateLaunchSettings(body.PermissionMode, body.Settings)
	if err != nil || out == "" {
		return nil
	}
	return []byte(out)
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
