package acp

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/sessionenv"
)

// Switching a running session's model and effort level (muster #936), against the
// stand-in agent. Like the measured release it lists a model's effort levels only
// while that model is chosen, and comes back on its default after a resume.

var lowHigh = []string{"low", "high"}

// switchRig is a driver that has read its models, with a session on it. The
// stand-in's models take the levels given.
func switchRig(t *testing.T, levels map[string][]string) (*rig, Config, *Driver, fleet.Session) {
	t.Helper()
	r, cfg := probeRig(t, time.Hour)
	r.script(script{Levels: levels})
	d := open(t, cfg)
	waitModels(t, d)
	r.nothingLeft(d, "the probe")
	return r, cfg, d, mustCreate(t, d, in(t.TempDir()))
}

// set is each setting the agent was asked for after the first skip messages, as
// "option value".
func (r *rig) set(skip int) (out []string) {
	for _, m := range r.got()[skip:] {
		if m["method"] == "session/set_config_option" {
			params, _ := m["params"].(map[string]any)
			option, _ := params["configId"].(string)
			value, _ := params["value"].(string)
			out = append(out, option+" "+value)
		}
	}
	return out
}

func switchModel(t *testing.T, d *Driver, s fleet.Session, model string) fleet.DeliveryReceipt {
	t.Helper()
	got, err := d.SwitchModel(t.Context(), fleet.Request{}, s.SessionRef, model)
	must(t, err)
	return got
}

func switchEffort(t *testing.T, d *Driver, s fleet.Session, level string) fleet.DeliveryReceipt {
	t.Helper()
	got, err := d.SwitchEffort(t.Context(), fleet.Request{}, s.SessionRef, level)
	must(t, err)
	return got
}

func confirmed(t *testing.T, s fleet.Session, got fleet.DeliveryReceipt) {
	t.Helper()
	if got.Outcome != fleet.OutcomeSubmitted || got.SwitchedRun == nil || !got.SwitchedRun.Equal(*s.StartedAt) {
		t.Fatalf("the switch answered %+v of the session started %v", got, s.StartedAt)
	}
}

func unconfirmed(t *testing.T, got fleet.DeliveryReceipt, want fleet.Outcome, says string) {
	t.Helper()
	if got.Outcome != want || got.SwitchedRun != nil || got.EffortDropped || !strings.Contains(got.Reason, says) {
		t.Errorf("the switch answered %+v, want %s saying %q", got, want, says)
	}
}

func startOf(d *Driver, s fleet.Session) startRecord { return *d.find(s.ID).record().Start }

// The declaration comes from the probe: each model, and each level that any of
// them takes. An id that a typed switch refuses is in it.
func TestSwitch_Declared(t *testing.T) {
	r, cfg := probeRig(t, time.Hour)
	r.script(script{MuteAt: "session/new"})
	d := open(t, cfg)
	eventually(t, "the probe asks for a session", func() bool { return slices.Contains(r.methods(), "session/new") })
	if sw := d.Capabilities().Switch; sw != nil {
		t.Errorf("before the models are read the switch is %+v", sw)
	}
	must(t, d.Shutdown())

	r.script(script{Levels: map[string][]string{"a/two": lowHigh}})
	d = open(t, cfg)
	m := waitModels(t, d)
	if !slices.Equal(m.Efforts["a/two"], lowHigh) || len(m.Efforts) != 2 || len(m.Efforts["a/one"]) != 0 || m.Efforts["a/one"] == nil {
		t.Errorf("the efforts are %#v", m.Efforts)
	}
	sw := d.Capabilities().Switch
	if sw == nil || sw.Model == nil || sw.Effort == nil || !slices.Equal(sw.Model.Values, standInModels) || !slices.Equal(sw.Effort.Values, lowHigh) {
		t.Fatalf("the switch is %+v", sw)
	}
	// The caller's own copy cannot change what is kept.
	m.Efforts["a/two"][0] = "changed"
	if got := d.Models().Efforts["a/two"]; !slices.Equal(got, lowHigh) {
		t.Errorf("the levels became %v", got)
	}
}

func TestSwitch_NoLevelsNoEffortSwitch(t *testing.T) {
	_, _, d, _ := switchRig(t, nil)
	sw := d.Capabilities().Switch
	if sw == nil || sw.Model == nil || sw.Effort != nil || d.Models().Efforts != nil {
		t.Errorf("the switch is %+v, the efforts %v", sw, d.Models().Efforts)
	}
}

// What was switched to is set again when the agent is started again, and holds
// over a restart of the service.
func TestSwitch_StaysOverAStartOfTheAgentAgain(t *testing.T) {
	r, cfg, d, s := switchRig(t, map[string][]string{"a/two": lowHigh})
	before := len(r.got())
	confirmed(t, s, switchModel(t, d, s, "a/two"))
	confirmed(t, s, switchEffort(t, d, s, "high"))
	if got := r.set(before); !slices.Equal(got, []string{"model a/two", "effort high"}) {
		t.Errorf("the agent was asked %v", got)
	}
	if got := startOf(d, s); got.Model != "a/two" || got.Effort != "high" {
		t.Errorf("the record starts %+v", got)
	}

	starts, before := len(r.starts()), len(r.got())
	kill(t, d, s)
	r.restarted(d, s, starts+1)
	if got := r.set(before); !slices.Equal(got, []string{"model a/two", "effort high"}) {
		t.Errorf("after the agent ended it was asked %v", got)
	}

	// A service that restarts adopts the live agent and keeps the record.
	must(t, d.Shutdown())
	d = open(t, cfg)
	waitStatus(t, d, s, fleet.StatusIdle)
	if got := startOf(d, s); got.Model != "a/two" || got.Effort != "high" {
		t.Errorf("after a restart the record starts %+v", got)
	}
	waitModels(t, d)
	starts, before = len(r.starts()), len(r.got())
	kill(t, d, s)
	r.restarted(d, s, starts+1)
	if got := r.set(before); !slices.Contains(got, "model a/two") || !slices.Contains(got, "effort high") {
		t.Errorf("after both were restarted the agent was asked %v", got)
	}
	mustClose(t, d, s)
	r.nothingLeft(d, "the close")
}

// The level stays where the new model takes it, set again since the agent gives a
// model its own, and is dropped where it does not.
func TestSwitch_TheEffortWithAnotherModel(t *testing.T) {
	r, _, d, s := switchRig(t, map[string][]string{"a/one": lowHigh, "a/two": lowHigh})
	confirmed(t, s, switchEffort(t, d, s, "high"))
	before := len(r.got())
	got := switchModel(t, d, s, "a/two")
	confirmed(t, s, got)
	if got.EffortDropped || startOf(d, s).Effort != "high" || !slices.Equal(r.set(before), []string{"model a/two", "effort high"}) {
		t.Errorf("answered %+v, record %+v, asked %v", got, startOf(d, s), r.set(before))
	}
	mustClose(t, d, s)
}

func TestSwitch_AModelWithoutTheEffort(t *testing.T) {
	r, _, d, s := switchRig(t, map[string][]string{"a/two": lowHigh})
	confirmed(t, s, switchModel(t, d, s, "a/two"))
	confirmed(t, s, switchEffort(t, d, s, "high"))
	got := switchModel(t, d, s, "a/one")
	confirmed(t, s, got)
	if !got.EffortDropped || !strings.Contains(got.Reason, "no longer set") {
		t.Errorf("the switch answered %+v", got)
	}
	if got := startOf(d, s); got.Model != "a/one" || got.Effort != "" {
		t.Errorf("the record starts %+v", got)
	}
	unconfirmed(t, switchEffort(t, d, s, "low"), fleet.OutcomeRefused, "takes no effort level")
	starts, before := len(r.starts()), len(r.got())
	kill(t, d, s)
	r.restarted(d, s, starts+1)
	if got := r.set(before); !slices.Equal(got, []string{"model a/one"}) {
		t.Errorf("after the agent ended it was asked %v", got)
	}
	mustClose(t, d, s)
}

func TestSwitch_ALevelTheSessionsModelDoesNotTake(t *testing.T) {
	r, _, d, s := switchRig(t, map[string][]string{"a/one": {"low"}, "a/two": {"max"}})
	before := len(r.got())
	unconfirmed(t, switchEffort(t, d, s, "max"), fleet.OutcomeRefused, "it takes [low]")
	if got := r.set(before); len(got) != 0 {
		t.Errorf("the agent was asked %v", got)
	}
	mustClose(t, d, s)
}

// Nothing is asked of the agent under a turn, and the record is not changed.
func TestSwitch_NotUnderATurn(t *testing.T) {
	r, _, d, s := switchRig(t, nil)
	mustQueue(t, d, s, "WAIT one")
	r.waitPrompts(1)
	before := len(r.got())
	got := switchModel(t, d, s, "a/two")
	unconfirmed(t, got, fleet.OutcomeRefused, "a turn is running")
	if !got.ClearsByItself || len(r.set(before)) != 0 || startOf(d, s).Model != "" {
		t.Errorf("answered %+v, asked %v, record %+v", got, r.set(before), startOf(d, s))
	}
	r.release("one")
	waitStatus(t, d, s, fleet.StatusIdle)
	confirmed(t, s, switchModel(t, d, s, "a/two"))
	mustClose(t, d, s)
}

func TestSwitch_TheAgentDoesNotConfirm(t *testing.T) {
	r, _, d, s := switchRig(t, nil)
	r.script(script{SwitchFails: "model"})
	got := switchModel(t, d, s, "a/two")
	unconfirmed(t, got, fleet.OutcomeRefused, "the agent refused the model")
	if strings.Contains(got.Reason, "/some/private/path") {
		t.Errorf("the receipt repeats the agent: %q", got.Reason)
	}
	r.script(script{SwitchMute: "model"})
	unconfirmed(t, switchModel(t, d, s, "a/two"), fleet.OutcomeUnknown, "not known whether")
	if startOf(d, s).Model != "" {
		t.Errorf("the record starts %+v", startOf(d, s))
	}
	r.script(script{})
	confirmed(t, s, switchModel(t, d, s, "a/two"))
	mustClose(t, d, s)
}

// A record that cannot be written is not a confirmed switch.
func TestSwitch_TheRecordCannotBeWritten(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a folder that is closed to it")
	}
	_, _, d, s := switchRig(t, nil)
	dir := d.records.Dir()
	must(t, os.Chmod(dir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	unconfirmed(t, switchModel(t, d, s, "a/two"), fleet.OutcomeUnknown, "could not be written")
	must(t, os.Chmod(dir, 0o700))
	if startOf(d, s).Model != "" {
		t.Errorf("the record starts %+v", startOf(d, s))
	}
	mustClose(t, d, s)
}

func TestSwitch_Refusals(t *testing.T) {
	_, _, d, s := switchRig(t, nil)
	_, err := d.SwitchModel(t.Context(), fleet.Request{}, s.SessionRef, "a/three")
	var e *fleet.Error
	if !errors.As(err, &e) || e.Reason != fleet.ReasonSwitchValueNotOffered {
		t.Errorf("a model that is not listed answered %v", err)
	}
	_, err = d.SwitchModel(t.Context(), fleet.Request{}, fleet.SessionRef{Machine: "testbox", ID: "ses_nobody"}, "a/two")
	if kind, _ := kindOf(err); kind != fleet.ErrorNotFound {
		t.Errorf("a session that is not there answered %v", err)
	}
	other := s.StartedAt.Add(-time.Hour)
	_, err = d.SwitchModel(t.Context(), fleet.Request{Expect: fleet.Expectation{StartedAt: &other}}, s.SessionRef, "a/two")
	if !errors.Is(err, fleet.ErrAmbiguousTarget) {
		t.Errorf("another session was meant and the answer is %v", err)
	}
	// A dead session is refused, and nothing changes.
	d.dead(d.find(s.ID), "it ended")
	unconfirmed(t, switchModel(t, d, s, "a/two"), fleet.OutcomeRefused, "has ended")
}

// A record of an earlier build says nothing of the settings: the model is
// switched by the id the measured agent has, and the effort is refused.
func TestSwitch_ARecordOfAnEarlierBuild(t *testing.T) {
	r, _, d, s := switchRig(t, map[string][]string{"a/one": lowHigh, "a/two": lowHigh})
	must(t, d.change(d.find(s.ID), false, func(rec *record) { rec.Offers, rec.Env = nil, nil }))
	env, err := d.Environment(t.Context(), fleet.Request{}, s.SessionRef)
	must(t, err)
	if env.Known || env.Reason == "" || len(env.Names) != 0 {
		t.Errorf("the environment is %+v", env)
	}
	unconfirmed(t, switchEffort(t, d, s, "high"), fleet.OutcomeRefused, "switch its model once")
	before := len(r.got())
	confirmed(t, s, switchModel(t, d, s, "a/two"))
	if got := r.set(before); !slices.Equal(got, []string{"model a/two"}) {
		t.Errorf("the agent was asked %v", got)
	}
	confirmed(t, s, switchEffort(t, d, s, "high"))
	mustClose(t, d, s)
}

// Through the routes: the session reads what it was switched to, also after its
// agent was started again, and the level goes with a model that has none.
func TestHTTP_ASwitchedModel(t *testing.T) {
	r, cfg := probeRig(t, time.Hour)
	r.script(script{Levels: map[string][]string{"a/two": lowHigh}})
	c := serve(t, cfg)
	var made fleet.Session
	c.call("POST", "/v1/machines/testbox/sessions", `{"runtime":"agent","cwd":`+strconv.Quote(t.TempDir())+`}`, 201, &made)
	at := "/v1/machines/testbox/sessions/" + made.ID

	eventually(t, "the runtime declares the switch", func() bool {
		var list fleet.Collection[fleet.RuntimeInfo]
		c.call("GET", "/v1/runtimes", "", 200, &list)
		for _, row := range list.Items() {
			if sw := row.Capabilities.Switch; row.Runtime == "agent" && sw != nil && sw.Effort != nil {
				return slices.Equal(sw.Model.Values, standInModels)
			}
		}
		return false
	})
	read := func() (got fleet.Session) {
		c.call("GET", at, "", 200, &got)
		return got
	}
	var receipt fleet.DeliveryReceipt
	c.call("POST", at+"/model", `{"model":"a/two"}`, 200, &receipt)
	c.call("POST", at+"/effort", `{"effort":"high"}`, 200, &receipt)
	if got := read(); got.Model != "a/two" || got.Effort != "high" {
		t.Errorf("the session reads model %q effort %q", got.Model, got.Effort)
	}
	c.call("POST", at+"/model", `{"model":"a/three"}`, 400, nil)

	starts := len(r.starts())
	var env fleet.SessionEnvironment
	c.call("GET", at+"/environment", "", 200, &env)
	if !env.Known || !slices.Contains(env.Names, "HOME") || !slices.Contains(env.Names, passwordEnv) || len(env.Path) == 0 {
		t.Errorf("the environment is %+v", env)
	}
	// The agent ends during a turn, and is started again.
	c.call("POST", at+"/input", `{"text":"DIE","submit":true}`, 200, &receipt)
	eventually(t, "a new agent is up", func() bool { return len(r.starts()) > starts && read().State.Status == fleet.StatusIdle })
	if got := read(); got.Model != "a/two" || got.Effort != "high" {
		t.Errorf("after the agent was started again the session reads model %q effort %q", got.Model, got.Effort)
	}
	c.call("POST", at+"/model", `{"model":"a/one"}`, 200, &receipt)
	if got := read(); got.Model != "a/one" || got.Effort != "" {
		t.Errorf("the session reads model %q effort %q", got.Model, got.Effort)
	}
}

// muster #936: the runtime's row names the provider keys its sessions are given,
// and never a value or a path.
func TestCredentials_TheKeysASessionIsGiven(t *testing.T) {
	_, cfg := sessionRig(t)
	key := filepath.Join(t.TempDir(), "key")
	must(t, os.WriteFile(key, []byte("sk-test-value"), 0o600))
	cfg.SessionEnv = []sessionenv.Entry{
		{Name: "OPENAI_API_KEY", FromFile: key},
		{Name: "DEEPSEEK_API_KEY", FromFile: key + "-gone"},
		{Name: "ANTHROPIC_API_KEY", FromFile: key, AppliesTo: sessionenv.Scope{Runtimes: []string{"another"}}},
		{Name: "SOMETHING_ELSE", FromFile: key},
	}
	d := open(t, cfg)
	got := d.Credentials()
	if len(got) != 2 || got[0].Provider != "deepseek" || got[0].State != fleet.CredentialDegraded || got[0].Reason == "" ||
		got[1].Provider != "openai" || got[1].State != fleet.CredentialUsable || got[1].Source != fleet.SourceOperatorEnv {
		t.Fatalf("the credentials are %+v", got)
	}
	for _, row := range got {
		if strings.Contains(row.Reason, "sk-test-value") || strings.Contains(row.Reason, filepath.Dir(key)) {
			t.Errorf("the row says %q", row.Reason)
		}
	}
}

// muster #956: a create may name a level its model takes. It is set after the
// model, recorded, and set again when the agent is started again.
func TestCreate_AnEffort(t *testing.T) {
	r, _, d, first := switchRig(t, map[string][]string{"a/two": lowHigh})
	mustClose(t, d, first)
	if pins := d.Capabilities().SupportsPin; !pins.Model || !pins.Effort {
		t.Errorf("with levels read the pins are %+v", pins)
	}
	spec := in(t.TempDir())
	spec.Model, spec.Effort = "a/two", "high"
	before := len(r.got())
	s := mustCreate(t, d, spec)
	if got := r.set(before); !slices.Equal(got, []string{"model a/two", "effort high"}) {
		t.Errorf("the agent was asked %v", got)
	}
	if got := startOf(d, s); got.Model != "a/two" || got.Effort != "high" {
		t.Errorf("the record starts %+v", got)
	}
	if o := d.find(s.ID).record().Offers; o == nil || o.Effort != "effort" || !slices.Equal(o.Levels, lowHigh) {
		t.Errorf("the record offers %+v", o)
	}

	starts, before := len(r.starts()), len(r.got())
	kill(t, d, s)
	r.restarted(d, s, starts+1)
	if got := r.set(before); !slices.Equal(got, []string{"model a/two", "effort high"}) {
		t.Errorf("after the agent ended it was asked %v", got)
	}
	mustClose(t, d, s)
}

// A level the read of the models says the model does not take is refused before
// anything of the session exists.
func TestCreate_AnEffortTheModelDoesNotTake(t *testing.T) {
	r, _, d, first := switchRig(t, map[string][]string{"a/two": lowHigh})
	mustClose(t, d, first)
	for _, c := range []struct{ model, says string }{
		{"a/two", "takes low, high"},
		{"a/one", "takes no effort level"},
	} {
		spec := in(t.TempDir())
		spec.Model, spec.Effort = c.model, "max"
		starts := len(r.starts())
		_, err := create(d, spec)
		if kind, _ := kindOf(err); kind != fleet.ErrorUnsupported || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: the create answered %v, want unsupported saying %q", c.model, err, c.says)
		}
		if got := len(r.starts()); got != starts {
			t.Errorf("%s: the agent was started %d times for a create refused beforehand", c.model, got-starts)
		}
		r.nothingLeft(d, "the refused level")
	}
}

// Where the levels are not read the level is carried, and the new session's own
// answer judges it: nothing is left of one it refuses.
func TestCreate_AnEffortWithTheLevelsUnread(t *testing.T) {
	r, cfg := sessionRig(t)
	r.script(script{Levels: map[string][]string{"a/two": lowHigh}})
	d := open(t, cfg)
	if d.Capabilities().SupportsPin.Effort {
		t.Error("an effort pin is declared with no level read")
	}
	spec := in(t.TempDir())
	spec.Model, spec.Effort = "a/two", "max"
	_, err := create(d, spec)
	if kind, _ := kindOf(err); kind != fleet.ErrorUnsupported || !strings.Contains(err.Error(), "does not take the effort level") {
		t.Errorf("a level the session does not offer answered %v", err)
	}
	r.nothingLeft(d, "the refused level")

	spec.Effort = "low"
	s := mustCreate(t, d, spec)
	if got := startOf(d, s); got.Effort != "low" {
		t.Errorf("the record starts %+v", got)
	}
	mustClose(t, d, s)
}

// An agent that answers and keeps another level does not make the session.
func TestCreate_AnEffortTheAgentDoesNotTakeUp(t *testing.T) {
	r, cfg := sessionRig(t)
	r.script(script{Levels: map[string][]string{"a/two": lowHigh}, SwitchIgnores: "effort"})
	d := open(t, cfg)
	spec := in(t.TempDir())
	spec.Model, spec.Effort = "a/two", "high"
	_, err := create(d, spec)
	if kind, _ := kindOf(err); kind != fleet.ErrorUnsupported || !strings.Contains(err.Error(), "another effort level") {
		t.Errorf("the create answered %v", err)
	}
	r.nothingLeft(d, "the refused level")
}

// Over the service: the session reports the level its create named, also after
// its agent is started again.
func TestHTTP_ACreateWithAnEffort(t *testing.T) {
	r, cfg := probeRig(t, time.Hour)
	r.script(script{Levels: map[string][]string{"a/two": lowHigh}})
	c := serve(t, cfg)
	eventually(t, "the runtime declares the effort pin", func() bool {
		var list fleet.Collection[fleet.RuntimeInfo]
		c.call("GET", "/v1/runtimes", "", 200, &list)
		for _, row := range list.Items() {
			if row.Runtime == "agent" {
				return row.Capabilities.SupportsPin.Effort
			}
		}
		return false
	})
	cwd := strconv.Quote(t.TempDir())
	c.call("POST", "/v1/machines/testbox/sessions", `{"runtime":"agent","effort":"high","cwd":`+cwd+`}`, 400, nil)
	var made fleet.Session
	c.call("POST", "/v1/machines/testbox/sessions", `{"runtime":"agent","model":"a/two","effort":"high","cwd":`+cwd+`}`, 201, &made)
	at := "/v1/machines/testbox/sessions/" + made.ID
	read := func() (got fleet.Session) {
		c.call("GET", at, "", 200, &got)
		return got
	}
	if got := read(); got.Model != "a/two" || got.Effort != "high" {
		t.Errorf("the session reads model %q effort %q", got.Model, got.Effort)
	}
	starts, asked := len(r.starts()), len(r.got())
	var receipt fleet.DeliveryReceipt
	c.call("POST", at+"/input", `{"text":"DIE","submit":true}`, 200, &receipt)
	eventually(t, "a new agent is up", func() bool { return len(r.starts()) > starts && read().State.Status == fleet.StatusIdle })
	if got := r.set(asked); !slices.Equal(got, []string{"model a/two", "effort high"}) {
		t.Errorf("after the agent ended it was asked %v", got)
	}
	if got := read(); got.Model != "a/two" || got.Effort != "high" {
		t.Errorf("after the agent was started again the session reads model %q effort %q", got.Model, got.Effort)
	}
}
