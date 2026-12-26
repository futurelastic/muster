package codex

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"slices"
	"strings"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/keeper"
)

// The service's own messaging tool (ADR 639, ADR 901 § 3): the tool server a session
// lists and sends to other sessions with. It authenticates as the session, with a
// credential minted for it. It never refuses a start: a session without it says why.

// messagingName opens the name of the tool server, and a digest of the session's token
// ends it, so that nothing written beforehand can have the same one.
const messagingName = "muster-sessions"

// tokenMask is what a journal shows in place of the session's own credential.
const tokenMask = "session-credential"

// Why a session is without the tool. Fixed sentences: the server's own error can hold an
// address.
const (
	messagingNoFeature = "this machine gives sessions no credential of their own (sessionCredentials is off), and the tool authenticates with one"
	messagingNoToken   = "the file holding the session's credential cannot be read, and the tool authenticates with it"
	messagingNoAddress = "the service has no loopback address for the session to reach it on"
	messagingOlder     = "the session was started before the tool was offered on this runtime"
	messagingMoved     = "the service's address has changed since the session was started"
	messagingPending   = "the session's Codex server has not said yet whether the tool connected"
	messagingFailed    = "the session's Codex server could not connect to the tool"
)

// messagingRecord is what a session's record keeps of the tool. It holds no credential.
type messagingRecord struct {
	// URL is the address the session was given, "" when it was given no tool.
	URL string `json:"url,omitempty"`
	// Absent is why it was given none.
	Absent string `json:"absent,omitempty"`
}

// messagingStart is what one start gives its thread.
type messagingStart struct {
	record messagingRecord
	name   string
	token  string
}

// messagingFor decides it from the session's credential, whose file is at path.
func (d *Driver) messagingFor(path string) messagingStart {
	absent := func(why string) messagingStart { return messagingStart{record: messagingRecord{Absent: why}} }
	if d.credentials == nil {
		return absent(messagingNoFeature)
	}
	raw, err := os.ReadFile(path)
	token := string(bytes.TrimSpace(raw))
	switch {
	case err != nil || token == "":
		return absent(messagingNoToken)
	case d.messagingURL == "":
		m := absent(messagingNoAddress)
		m.token = token // still a secret of the session
		return m
	}
	sum := sha256.Sum256([]byte("muster messaging tool name\x00" + token))
	return messagingStart{record: messagingRecord{URL: d.messagingURL}, name: messagingName + "-" + hex.EncodeToString(sum[:4]), token: token}
}

// servers is the `mcp_servers` of a thread, nil for none. shown is the form a journal
// gets, which has the names and no credential.
//
// Without the approval mode Codex asks before each call, or refuses it where nothing may
// be asked (ADR 901 § 3). The tool is the service's own and can only list sessions and
// write to them, so it is approved in every permission mode.
func (m messagingStart) servers(shown bool) map[string]any {
	if m.name == "" {
		return nil
	}
	token := m.token
	if shown {
		token = "[secret:" + tokenMask + "]"
	}
	return map[string]any{m.name: map[string]any{
		"url":                         m.record.URL,
		"http_headers":                map[string]any{"Authorization": "Bearer " + token},
		"default_tools_approval_mode": "approve",
	}}
}

func (m messagingStart) masks() []keeper.Mask {
	if m.token == "" {
		return nil
	}
	return []keeper.Mask{{Name: tokenMask, Value: m.token}}
}

// messagingTool is what a session's state says of the tool. said is the server's newest
// word for the connection.
func (d *Driver) messagingTool(rec record, said string) *fleet.MessagingTool {
	without := func(why string) *fleet.MessagingTool { return &fleet.MessagingTool{Reason: why} }
	switch m := rec.Messaging; {
	case m == nil:
		return without(messagingOlder)
	case m.Absent != "":
		return without(m.Absent)
	case m.URL != d.messagingURL:
		return without(messagingMoved)
	case said == "ready":
		return &fleet.MessagingTool{Available: true}
	case said == "failed" || said == "cancelled":
		return without(messagingFailed)
	}
	return without(messagingPending)
}

// exemptLoopback adds the loopback names to NO_PROXY where the session has a proxy: the
// tool's address is on this machine, and its credential is not for a proxy to see.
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
