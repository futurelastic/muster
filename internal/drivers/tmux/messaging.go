package tmux

import (
	"encoding/json"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/sandbox"
	"github.com/futurelastic/muster/internal/sessioncred"
)

// The service's own messaging tool (ADR 639, ADR 640): the tool server a session
// lists and sends to other sessions with. It authenticates as the session, with
// the credential minted for it, and is named on the command line of every start,
// so a create, a resume and a relaunch all have it. It never refuses a start: a
// session without it says why.

// messagingName is the tool server's name, the same for every session: a resumed
// conversation then still calls its tools by the names it knows. Nothing written
// beforehand can take the name over, because a configuration named on the command
// line replaces one of the same name from the user or the project, and of two
// named there the later one wins (ADR 640).
const messagingName = "muster-sessions"

// Why a session is without the tool, or is not said to have it. Fixed sentences:
// an error from outside can hold an address or a path.
const (
	messagingNoFeature = "this machine gives sessions no credential of their own (sessionCredentials is off), and the tool authenticates with one"
	messagingBareExec  = "this machine starts sessions with no shell, so they are given no credential of their own, and the tool authenticates with one"
	messagingOwnArgv   = "this machine starts sessions with a command of its own, which the tool is not added to"
	messagingNoAddress = "the service has no loopback address for the session to reach it on"
	messagingClosed    = "the sandbox's network is closed, and on this system that closes loopback too, where the tool is"
	messagingNotGiven  = "the session was not started with the tool: it is older than the tool on this runtime, or this service did not start it"
	messagingMoved     = "the service's address has changed since the session was started"
	messagingPending   = "the session was given the tool and has not connected to it yet"
)

// WithMessagingTool makes every session this driver starts connect to the
// service's messaging tool (muster #640). url answers where a session reaches it
// on this machine's loopback, "" when nowhere. It is asked at each start and each
// read, because the listeners are bound after the driver is built.
func WithMessagingTool(url func() string) Option {
	return func(d *Driver) { d.messagingURL = url }
}

// messagingFor is what one start gives a session that holds credential: the
// arguments to add to the agent's command, none when it is not to have the tool,
// and what the credential's record keeps of it. A driver nobody gave the tool to
// answers nothing at all.
//
// The arguments go at the END of the command: of two configurations named on it
// with the same server, the later one wins.
func (d *Driver) messagingFor(spec fleet.SessionSpec, mechanism string, credential *sessioncred.Pending) ([]string, sessioncred.ToolMark, error) {
	absent := func(why string) ([]string, sessioncred.ToolMark, error) {
		return nil, sessioncred.ToolMark{Absent: why}, nil
	}
	if d.messagingURL == nil || credential == nil {
		return nil, sessioncred.ToolMark{}, nil
	}
	if !d.buildsClaudeArgv {
		return absent(messagingOwnArgv)
	}
	url := d.messagingURL()
	switch {
	case url == "":
		return absent(messagingNoAddress)
	case spec.Sandbox != nil && spec.Sandbox.Network == fleet.SandboxNetworkClosed && mechanism == sandbox.MechanismLinux:
		return absent(messagingClosed)
	}
	config, err := messagingConfig(url, credential.Path())
	if err != nil {
		return nil, sessioncred.ToolMark{}, err
	}
	return []string{
		// A call of the tool is not asked about, in any permission mode that
		// takes an allow rule: it can only list sessions and write to them
		// (ADR 639). A deny rule of the user's or the project's still wins.
		"--allowedTools", "mcp__" + messagingName,
		"--mcp-config", config,
	}, sessioncred.ToolMark{URL: url}, nil
}

// messagingConfig is the tool server as the agent is given it. It holds no
// credential: the agent runs headersHelper as it connects, which reads the
// session's own token file. So the token is on no command line and in no
// configuration, and `printf` is the shell's own, so reading it starts no
// program whose arguments hold it.
//
// The file is named by its path, not by MUSTER_SESSION_TOKEN_FILE, so that a
// settings file setting that variable cannot point the tool at another file.
func messagingConfig(url, tokenPath string) (string, error) {
	quoted := "'" + strings.ReplaceAll(tokenPath, "'", `'\''`) + "'"
	helper := `printf '{"Authorization":"Bearer %s"}' "$(cat ` + quoted + `)"`
	raw, err := json.Marshal(map[string]any{"mcpServers": map[string]any{
		messagingName: map[string]string{"type": "http", "url": url, "headersHelper": helper},
	}})
	return string(raw), err
}

// loopbackExemptScript adds the loopback names to NO_PROXY where the session has
// a proxy, then becomes the command it was given. The agent otherwise sends the
// tool's loopback calls, credential included, to the proxy.
//
// It runs inside the login shell, after the startup files, because a proxy set
// there is as real as one the create carried. A NO_PROXY holding `*` exempts
// everything already, and stops doing so with a name beside it.
const loopbackExemptScript = `if [ -n "$HTTP_PROXY$http_proxy$HTTPS_PROXY$https_proxy$ALL_PROXY$all_proxy" ]; then
  case "$NO_PROXY$no_proxy" in
  *'*'*) ;;
  *)
    NO_PROXY="${NO_PROXY:+$NO_PROXY,}${no_proxy:+$no_proxy,}127.0.0.1,localhost,::1"
    no_proxy="$NO_PROXY"
    export NO_PROXY no_proxy
    ;;
  esac
fi
exec "$@"`

// exemptLoopback is argv started through loopbackExemptScript.
func exemptLoopback(argv []string) []string {
	return append([]string{"/bin/sh", "-c", loopbackExemptScript, "sh"}, argv...)
}

// messagingToolOf is what the state of the session id, started at started, says
// of the tool: nil when this driver was never given it to offer.
func (d *Driver) messagingToolOf(id string, started time.Time) *fleet.MessagingTool {
	without := func(why string) *fleet.MessagingTool { return &fleet.MessagingTool{Reason: why} }
	switch {
	case d.messagingURL == nil:
		return nil
	case d.sessionCreds == nil:
		return without(messagingNoFeature)
	case d.bareExec:
		return without(messagingBareExec)
	}
	mark, ok := d.sessionCreds.ToolOf(d.runtime, id, started)
	switch {
	case !ok:
		return without(messagingNotGiven)
	case mark.Absent != "":
		return without(mark.Absent)
	case mark.URL != d.messagingURL():
		return without(messagingMoved)
	case mark.Connected:
		return &fleet.MessagingTool{Available: true}
	}
	return without(messagingPending)
}

// messagingToolsOf is messagingToolOf for each row, by pane id.
func (d *Driver) messagingToolsOf(rows []paneRow) map[string]*fleet.MessagingTool {
	out := make(map[string]*fleet.MessagingTool, len(rows))
	for _, r := range rows {
		out[r.paneID] = d.messagingToolOf(r.session, r.created)
	}
	return out
}
