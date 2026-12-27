package acp

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"slices"
	"strings"

	fleet "github.com/futurelastic/muster"
)

// The service's own messaging tool (ADR 639, ADR 805 § 2): the tool server a
// session lists and sends to other sessions with. It authenticates as the session,
// with a credential minted for it, and is named in the session/new, session/resume
// or session/load that gives the agent the session. It never refuses a start: a
// session without it says why.

// messagingName opens the name of the tool server, and a digest of the session's
// token ends it, so that nothing written beforehand can have the same one.
const messagingName = "muster-sessions"

// tokenMask is what a journal shows in place of the session's own credential.
const tokenMask = "session-credential"

// Why a session is without the tool, or is not said to have it. Fixed sentences:
// an error from outside can hold an address.
const (
	messagingNoFeature = "this machine gives sessions no credential of their own (sessionCredentials is off), and the tool authenticates with one"
	messagingNoToken   = "the file holding the session's credential cannot be read, and the tool authenticates with it"
	messagingNoAddress = "the service has no loopback address for the session to reach it on"
	messagingNoHTTP    = "the agent takes no tool server over HTTP"
	messagingOlder     = "the session was started before the tool was offered on this runtime"
	messagingMoved     = "the service's address has changed since the session's agent was started"
	messagingUnsaid    = "the session was given the tool; the agent does not say whether it connected, and has not called it yet"
)

// toolRecord is what a session's record keeps of the tool. It holds no credential.
type toolRecord struct {
	// Name and URL are what the agent was given, "" when it was given no tool.
	Name string `json:"name,omitempty"`
	URL  string `json:"url,omitempty"`
	// Absent is why it was given none.
	Absent string `json:"absent,omitempty"`
}

// toolStart is what one start of an agent gives it.
type toolStart struct {
	record toolRecord
	token  string
}

// toolFor decides it from the session's credential, whose file is at path.
func (d *Driver) toolFor(path string) toolStart {
	absent := func(why string) toolStart { return toolStart{record: toolRecord{Absent: why}} }
	if d.credentials == nil {
		return absent(messagingNoFeature)
	}
	raw, err := os.ReadFile(path)
	token := string(bytes.TrimSpace(raw))
	switch {
	case err != nil || token == "":
		return absent(messagingNoToken)
	case d.messagingURL == "":
		t := absent(messagingNoAddress)
		t.token = token // still a secret of the session
		return t
	}
	sum := sha256.Sum256([]byte("muster messaging tool name\x00" + token))
	return toolStart{record: toolRecord{Name: messagingName + "-" + hex.EncodeToString(sum[:4]), URL: d.messagingURL}, token: token}
}

// without is t for an agent that cannot be given the tool.
func (t toolStart) without(why string) toolStart {
	if t.record.Name == "" {
		return t
	}
	return toolStart{record: toolRecord{Absent: why}, token: t.token}
}

// servers is the `mcpServers` of the session, never nil. Its line holds the
// credential, which the keeper was told to mask when the agent was started.
func (t toolStart) servers() []any {
	if t.record.Name == "" {
		return []any{}
	}
	return []any{map[string]any{"type": "http", "name": t.record.Name, "url": t.record.URL,
		"headers": []any{map[string]string{"name": "Authorization", "value": "Bearer " + t.token}}}}
}

// messagingTool is what a session's state says of the tool. The protocol never
// says that a tool server connected, so only a call of one of its tools shows it.
func (d *Driver) messagingTool(rec record, called bool) *fleet.MessagingTool {
	without := func(why string) *fleet.MessagingTool { return &fleet.MessagingTool{Reason: why} }
	switch t := rec.Tool; {
	case t == nil:
		return without(messagingOlder)
	case t.Absent != "":
		return without(t.Absent)
	case t.URL != d.messagingURL:
		return without(messagingMoved)
	case called:
		return &fleet.MessagingTool{Available: true}
	}
	return without(messagingUnsaid)
}

// exemptLoopback adds the loopback names to NO_PROXY where the session has a
// proxy: the tool's address is on this machine, and its credential is not for a
// proxy to see.
func exemptLoopback(env map[string]string) {
	proxied := slices.ContainsFunc([]string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy"},
		func(name string) bool { return env[name] != "" })
	if !proxied || strings.Contains(env["NO_PROXY"]+env["no_proxy"], "*") {
		return // `*` exempts everything already, and stops doing so with a name beside it
	}
	var list []string
	for _, entry := range strings.Split(env["NO_PROXY"]+","+env["no_proxy"]+",127.0.0.1,localhost,::1", ",") {
		if entry = strings.TrimSpace(entry); entry != "" && !slices.Contains(list, entry) {
			list = append(list, entry)
		}
	}
	env["NO_PROXY"] = strings.Join(list, ",")
	env["no_proxy"] = env["NO_PROXY"]
}
