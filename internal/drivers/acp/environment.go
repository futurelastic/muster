package acp

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/sessionenv"
)

// What a session's process received, and which provider keys a session can be
// given (ADR 805 § 1, muster #936). The environment is built and never inherited,
// so the driver knows the whole of it: it keeps the names, and never a value.

// envRecord is what a start gave the agent's process, by name.
type envRecord struct {
	Names []string  `json:"names"`
	Path  []string  `json:"path,omitempty"`
	At    time.Time `json:"at"`
}

func (d *Driver) startedWith(env map[string]string) *envRecord {
	return &envRecord{Names: slices.Sorted(maps.Keys(env)), Path: filepath.SplitList(env["PATH"]), At: d.now().UTC().Truncate(time.Millisecond)}
}

// Environment implements driver.EnvironmentReporter, of the newest start of the
// session's agent.
func (d *Driver) Environment(_ context.Context, _ fleet.Request, ref fleet.SessionRef) (fleet.SessionEnvironment, error) {
	s := d.find(ref.ID)
	if s == nil {
		return fleet.SessionEnvironment{}, d.noSession(ref)
	}
	got := s.record().Env
	if got == nil {
		return fleet.SessionEnvironment{Reason: "an earlier build started the session's agent and did not record what it was given"}, nil
	}
	at := got.At
	return fleet.SessionEnvironment{Known: true, Names: slices.Clone(got.Names), Path: slices.Clone(got.Path), CapturedAt: &at}, nil
}

// Credentials implements driver.CredentialReporter: the provider API keys this
// machine's sessionEnv entries give a session of this runtime, in provider order.
// It holds no sign-in, and the agent's own store is in no session's home.
func (d *Driver) Credentials() []fleet.RuntimeCredential {
	rows := sessionenv.KeyRows{Runtime: d.runtime, Providers: d.profile.keyProviders}.Credentials(d.sessionEnv)
	sort.Slice(rows, func(i, j int) bool { return rows[i].Provider < rows[j].Provider })
	return rows
}
