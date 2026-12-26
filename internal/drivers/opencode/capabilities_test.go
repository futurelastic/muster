package opencode

import (
	"net/http"
	"testing"
)

// This driver's whole reason to exist (#55): it is the first local driver
// able to declare ObservesState: true, and it must declare its raw-key and
// resume limits honestly rather than optimistically.
func TestCapabilities_DeclaresObservedStateAndItsRealLimits(t *testing.T) {
	f := newFakeServer(t)
	d := newTestDriver(t, f)

	caps := d.Capabilities()

	if !caps.ObservesState {
		t.Error("ObservesState = false; this is the entire point of #55")
	}
	if caps.DeliversRawKeys {
		t.Error("DeliversRawKeys = true; this substrate has no screen for a raw key to land on")
	}
	if caps.ConfirmsDelivery {
		t.Error("ConfirmsDelivery = true; prompt_async's 204 is acceptance, not confirmation")
	}
	if caps.SupportsResume {
		t.Error("SupportsResume = true with no state directory; nothing is remembered across a restart (see package doc)")
	}
	if !caps.SupportsPin.Model {
		t.Error("SupportsPin.Model = false; Create genuinely honours a provider/model hint")
	}
	if !caps.SupportsPin.Agent {
		t.Error("SupportsPin.Agent = false; Create genuinely honours an agent hint")
	}
	if !caps.SupportsPin.Effort {
		t.Error("SupportsPin.Effort = false; Create honours an effort hint as the model's variant and checks it against the model's catalog (muster #657)")
	}
	if caps.Renames == nil || !*caps.Renames {
		t.Errorf("Renames = %v; the service holds the name and this driver sets the title (muster #872)", caps.Renames)
	}
	if !caps.ValidatesModel {
		t.Error("ValidatesModel = false; Create checks a model against the runtime's own catalog (#287)")
	}
	if caps.Source != "observed" {
		t.Errorf("Source = %q, want \"observed\" — a local driver describing itself", caps.Source)
	}
	if err := caps.Validate(); err != nil {
		t.Errorf("Validate: %v (§4.4: DeadlineMs must be positive)", err)
	}
}

func TestCapabilities_DeadlineIsConfigurable(t *testing.T) {
	f := newFakeServer(t)
	d, err := newDriverWithOptions(t, f, WithDeadline(1234))
	if err != nil {
		t.Fatal(err)
	}
	if got := d.Capabilities().DeadlineMs; got != 1234 {
		t.Errorf("DeadlineMs = %d, want 1234", got)
	}
}

// muster #665, #704: the driver claims reportsModelFacts on the 1.x line, where
// each listed model carries its input modalities and token budget, and does not
// on the 2.x line, whose catalog carries no per-model metadata (ADR 575). An
// absent input/context on 2.x must read as "this driver cannot say", not "the
// runtime named none". The fact is the runtime's own version (muster #704): a
// driver whose binary IS the admitted 2.x build must report false, not the 1.x
// default, so the claim holds for a driver that starts the real 2.x binary
// itself and not only for a shared server the caller marked 2.x.
func TestCapabilities_ReportsModelFactsOnlyOnTheWireThatCarriesThem(t *testing.T) {
	if iso, _ := newIsolatedDriver(t); !iso.Capabilities().ReportsModelFacts {
		t.Error("isolated mode reads the 1.x catalog and should report the facts")
	}
	if shared := newTestDriver(t, newFakeServer(t)); !shared.Capabilities().ReportsModelFacts {
		t.Error("a shared 1.x server's catalog names the facts and the driver reads them")
	}
	// An isolated driver whose own binary is on the 2.x line — the admitted build
	// and a refused one alike — carries no per-model metadata.
	for _, v := range []string{"1.19.6", "2.6.6", "2.6.5"} {
		d := newVersionDriver(t, v)
		want := v == "1.19.6"
		if got := d.Capabilities().ReportsModelFacts; got != want {
			t.Errorf("isolated %s: ReportsModelFacts = %v, want %v", v, got, want)
		}
	}
	s := &wire2StandIn{reply: func(w http.ResponseWriter, path string) {}}
	wire2, _ := newWire2Driver(t, s)
	if wire2.Capabilities().ReportsModelFacts {
		t.Error("the 2.x catalog carries no per-model metadata, so the driver must not claim to report it")
	}
}
