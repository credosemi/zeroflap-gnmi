package linkstate

import (
	"testing"

	"github.com/credosemi/zf-gnmi/internal/model"
)

func TestLifecycle(t *testing.T) {
	r := New()
	r.Ensure("swp1")
	r.Ensure("swp2")
	if st, ok := r.Get("swp1"); !ok || st.Phase != model.LinkIdle {
		t.Fatalf("after Ensure, phase = %+v ok=%v, want idle", st, ok)
	}

	r.SetBusy("swp1", model.OpClearEventLogs)
	sa, _ := r.Get("swp1")
	if sa.Phase != model.LinkBusy || sa.Operation != model.OpClearEventLogs {
		t.Errorf("busy link = %+v, want busy clear-eventlogs", sa)
	}

	r.SetAt("swp1", 3, "remote", "media")
	sa, _ = r.Get("swp1")
	if sa.Dport != 3 || sa.Target != "remote" || sa.Side != "media" {
		t.Errorf("position = %+v, want dport3 remote media", sa)
	}

	r.SetIdle("swp1")
	sa, _ = r.Get("swp1")
	if sa.Phase != model.LinkIdle || sa.Operation != "" || sa.Dport != -1 || sa.Target != "" || sa.Side != "" {
		t.Errorf("idle link = %+v, want idle with cleared operation/type/position", sa)
	}
}

func TestSnapshotScopeAndSort(t *testing.T) {
	r := New()
	for _, iface := range []string{"swp10", "swp2", "swp1"} {
		r.Ensure(iface)
	}

	all := r.Snapshot(model.OpScope{})
	if len(all) != 3 {
		t.Fatalf("snapshot len = %d, want 3", len(all))
	}
	// swp2 sorts before swp10 (natural order).
	want := []string{"swp1", "swp2", "swp10"}
	for i, w := range want {
		if all[i].Interface != w {
			t.Errorf("sorted[%d] = %q, want %q", i, all[i].Interface, w)
		}
	}

	scoped := r.Snapshot(model.OpScope{Interface: "swp2"})
	if len(scoped) != 1 || scoped[0].Interface != "swp2" {
		t.Fatalf("scoped snapshot = %+v, want only swp2", scoped)
	}
}

func TestSnapshotIsCopy(t *testing.T) {
	r := New()
	r.Ensure("swp1")

	snap := r.Snapshot(model.OpScope{})
	snap[0].Phase = model.LinkBusy // mutate the copy

	if st, _ := r.Get("swp1"); st.Phase != model.LinkIdle {
		t.Errorf("snapshot shares backing state: got %q after mutating a copy", st.Phase)
	}
}

func TestSetInventoryCreatesAndPreservesPhase(t *testing.T) {
	r := New()
	// The probe is the first to touch swp5: it must appear in the view even
	// though no operation has ever run against it.
	inv := model.ModuleInventory{Probed: true, Present: true, IsCredo: false, Vendor: "ACME", State: model.ModuleUnknown}
	r.SetInventory("swp5", inv)
	st, ok := r.Get("swp5")
	if !ok {
		t.Fatal("swp5 not present after SetInventory; probe-only interfaces must appear")
	}
	if st.Phase != model.LinkIdle {
		t.Errorf("phase = %q, want idle", st.Phase)
	}
	if st.Inventory != inv {
		t.Errorf("inventory = %+v, want %+v", st.Inventory, inv)
	}

	// A busy operation's phase/position must survive a later inventory refresh.
	r.SetBusy("swp5", model.OpTelemetry)
	r.SetAt("swp5", 2, "local", "host")
	r.SetInventory("swp5", model.ModuleInventory{Probed: true, Present: true, IsCredo: true, State: model.ModuleReady})
	st, _ = r.Get("swp5")
	if st.Phase != model.LinkBusy || st.Dport != 2 {
		t.Errorf("after refresh mid-op = %+v, want still busy at dport2", st)
	}
	if !st.Inventory.IsCredo || st.Inventory.State != model.ModuleReady {
		t.Errorf("inventory not updated: %+v", st.Inventory)
	}
}

func TestModeDefaultAndSet(t *testing.T) {
	r := New()
	if got := r.Mode("swp1"); got != model.ModeDefault {
		t.Errorf("default mode = %q, want %q", got, model.ModeDefault)
	}
	if got := r.Mode("swp1"); got != model.ModeProvisioning {
		t.Errorf("default mode = %q, want provisioning (newly-seen interfaces start gated)", got)
	}
	r.SetMode("swp1", model.ModeDown)
	if got := r.Mode("swp1"); got != model.ModeDown {
		t.Errorf("mode after set = %q, want down", got)
	}
	// Mode is per-interface: swp2 keeps the default.
	if got := r.Mode("swp2"); got != model.ModeDefault {
		t.Errorf("unset interface mode = %q, want default", got)
	}

	r.Ensure("swp1")
	st, _ := r.Get("swp1")
	if st.Mode != model.ModeDown {
		t.Errorf("snapshot mode = %q, want down", st.Mode)
	}
}

func TestModePredicates(t *testing.T) {
	cases := []struct {
		mode                                            model.OperationMode
		observes, collects, allowsOps, allowsDisruptive bool
	}{
		{model.ModeDebug, true, true, true, true},
		{model.ModeProvisioning, true, false, true, false},
		{model.ModeStaging, true, true, true, false},
		{model.ModeProduction, true, true, true, false},
		{model.ModeDown, false, false, false, false},
	}
	for _, c := range cases {
		if got := c.mode.Observes(); got != c.observes {
			t.Errorf("%s observes = %v, want %v", c.mode, got, c.observes)
		}
		if got := c.mode.Collects(); got != c.collects {
			t.Errorf("%s collects = %v, want %v", c.mode, got, c.collects)
		}
		if got := c.mode.AllowsOps(); got != c.allowsOps {
			t.Errorf("%s allows ops = %v, want %v", c.mode, got, c.allowsOps)
		}
		if got := c.mode.AllowsDisruptive(); got != c.allowsDisruptive {
			t.Errorf("%s allows disruptive = %v, want %v", c.mode, got, c.allowsDisruptive)
		}
	}
}

func TestSetBusyIdle(t *testing.T) {
	r := New()
	r.SetBusy("swp1", model.OpClearEventLogs)
	st, ok := r.Get("swp1")
	if !ok || st.Phase != model.LinkBusy || st.Operation != model.OpClearEventLogs {
		t.Errorf("busy link = %+v ok=%v, want busy user clear-eventlogs", st, ok)
	}
	r.SetIdle("swp1")
	st, _ = r.Get("swp1")
	if st.Phase != model.LinkIdle || st.Operation != "" {
		t.Errorf("idle link = %+v, want idle with cleared operation/type", st)
	}
}

// TestSetModeDefault: a managed server's default (staging) applies to every
// interface the operator has not set; a set mode still wins.
func TestSetModeDefault(t *testing.T) {
	r := New()
	r.SetModeDefault(model.ModeStaging)
	if got := r.Mode("swp1"); got != model.ModeStaging {
		t.Errorf("default mode = %q, want staging", got)
	}
	r.SetMode("swp1", model.ModeProduction)
	if got := r.Mode("swp1"); got != model.ModeProduction {
		t.Errorf("set mode = %q, want production", got)
	}
	r.Ensure("swp2")
	if st, _ := r.Get("swp2"); st.Mode != model.ModeStaging {
		t.Errorf("snapshot mode = %q, want staging", st.Mode)
	}
}

func TestSetOnboarding(t *testing.T) {
	r := New()
	o := model.Onboarding{State: model.OnboardDone, Serial: "SN1", Job: 3}
	r.SetOnboarding("swp1", o)
	st, ok := r.Get("swp1")
	if !ok || st.Onboarding != o {
		t.Errorf("onboarding = %+v (ok %v), want %+v", st.Onboarding, ok, o)
	}
	if snap := r.Snapshot(model.OpScope{}); len(snap) != 1 || snap[0].Onboarding != o {
		t.Errorf("snapshot onboarding = %+v", snap)
	}
}
