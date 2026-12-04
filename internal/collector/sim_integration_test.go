package collector

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/credosemi/zf-gnmi/internal/config"
	"github.com/credosemi/zf-gnmi/internal/model"
	"github.com/credosemi/zf-gnmi/internal/store"
)

// TestSimSweep drives a full collector sweep against the simulator and checks
// that the store ends up with the expected fan-out of samples.
func TestSimSweep(t *testing.T) {
	forEachSimBackend(t, func(t *testing.T, backend string) {
		modules := "0:CFZ8D8S2M12BA1HW,1:CFZ4D4S1M12EA1OR"

		cfg := &config.Config{
			Sides:        []string{"Media", "Host"},
			Targets:      []string{"Local", "Remote"},
			ModuleRange:  "0-1",
			Concurrency:  4,
			Attempts:     3,
			OpTimeout:    15 * time.Second,
			PollInterval: time.Second,
			StateTTL:     0,
		}

		st := store.New()
		c := simCollector(t, backend, modules, cfg, st)
		c.setMode("swp1", model.ModeStaging)
		c.setMode("swp2", model.ModeStaging)
		if _, err := c.newTransport(); err != nil {
			t.Fatalf("newTransport: %v", err)
		}
		c.sweep(context.Background(), false)

		samples := st.Snapshot()
		// both modules advertise 2 datapaths via CMIS = 4 datapaths, ×2 sides ×2 targets.
		const want = (2 + 2) * 2 * 2
		if len(samples) != want {
			t.Fatalf("snapshot has %d samples, want %d", len(samples), want)
		}

		seenIface := map[string]bool{}
		for _, s := range samples {
			seenIface[s.Interface] = true
			if !s.Telemetry.LinkStatus {
				t.Errorf("%s dp %d %s/%s: LinkStatus false", s.Interface, s.Dport, s.Side, s.Target)
			}
			if s.Interface != "swp1" && s.Interface != "swp2" {
				t.Errorf("unexpected interface %q (modules 0/1 -> swp1/swp2)", s.Interface)
			}
		}
		if !seenIface["swp1"] || !seenIface["swp2"] {
			t.Errorf("expected samples for swp1 and swp2, got %v", seenIface)
		}
	})
}

// TestSetModesSpansInterfaceList confirms a multi-interface set-mode is recorded
// as one user job covering the whole list, and applies the mode to every member.
func TestSetModesSpansInterfaceList(t *testing.T) {
	cfg := &config.Config{
		Sides:        []string{"Media", "Host"},
		Targets:      []string{"Local", "Remote"},
		ModuleRange:  "0-1",
		Concurrency:  4,
		PollInterval: time.Second,
	}
	st := store.New()
	c := New(cfg, st)

	c.SetModes([]string{"swp1", "swp2"}, model.ModeDown)

	// Wait for the queued job to complete.
	deadline := time.Now().Add(2 * time.Second)
	var job *model.Job
	for time.Now().Before(deadline) {
		for _, j := range c.jobsReg.Snapshot() {
			if j.Kind == model.OpSetMode {
				jj := j
				job = &jj
				break
			}
		}
		if job != nil && job.State == model.OpCompleted {
			break
		}
		job = nil
		time.Sleep(5 * time.Millisecond)
	}
	if job == nil {
		t.Fatal("no completed set-mode job recorded")
	}
	if job.Scope != "swp1,swp2" {
		t.Errorf("job scope = %q, want swp1,swp2", job.Scope)
	}
	if job.Counts.Total != 2 || job.Counts.Succeeded != 2 {
		t.Errorf("counts = %+v, want total 2 succeeded 2", job.Counts)
	}
	if c.state.Mode("swp1") != model.ModeDown || c.state.Mode("swp2") != model.ModeDown {
		t.Errorf("modes = swp1:%q swp2:%q, want both down", c.state.Mode("swp1"), c.state.Mode("swp2"))
	}
}

// TestClearRegistersJob confirms clear-counters runs through the user-job queue
// and is recorded as a clear-counters job with a reconciled link count.
func TestClearRegistersJob(t *testing.T) {
	forEachSimBackend(t, func(t *testing.T, backend string) {
		modules := "0:CFZ8D8S2M12BA1HW,1:CFZ4D4S1M12EA1OR"

		cfg := &config.Config{
			Sides:        []string{"Media", "Host"},
			Targets:      []string{"Local", "Remote"},
			ModuleRange:  "0-1",
			Concurrency:  4,
			Attempts:     3,
			OpTimeout:    15 * time.Second,
			PollInterval: time.Second,
			StateTTL:     0,
		}

		st := store.New()
		c := simCollector(t, backend, modules, cfg, st)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		cleared, err := c.Clear(ctx, model.ClearScope{Interfaces: []string{"swp1"}})
		if err != nil {
			t.Fatalf("Clear: %v", err)
		}
		// swp1 advertises 2 datapaths × 2 sides × 2 targets = 8 links.
		if cleared != 8 {
			t.Fatalf("cleared = %d, want 8", cleared)
		}

		var job *model.Job
		for _, j := range c.jobsReg.Snapshot() {
			if j.Kind == model.OpClearCounters {
				jj := j
				job = &jj
				break
			}
		}
		if job == nil {
			t.Fatal("no clear-counters job recorded")
		}
		if job.State != model.OpCompleted {
			t.Errorf("job state = %q, want completed", job.State)
		}
		if job.Scope != "swp1" {
			t.Errorf("job scope = %q, want swp1", job.Scope)
		}
		if job.Counts.Total != 8 || job.Counts.Succeeded != 8 || job.Counts.Failed != 0 {
			t.Errorf("counts = %+v, want total 8 succeeded 8 failed 0", job.Counts)
		}
	})
}

// TestClearHonoursMode confirms clear-counters skips an interface whose
// operation_mode rejects user jobs, recording it as blocked and finishing the
// job as blocked when every matched interface is gated out.
func TestClearHonoursMode(t *testing.T) {
	forEachSimBackend(t, func(t *testing.T, backend string) {
		modules := "0:CFZ8D8S2M12BA1HW,1:CFZ4D4S1M12EA1OR"

		cfg := &config.Config{
			Sides:        []string{"Media", "Host"},
			Targets:      []string{"Local", "Remote"},
			ModuleRange:  "0-1",
			Concurrency:  4,
			Attempts:     3,
			OpTimeout:    15 * time.Second,
			PollInterval: time.Second,
			StateTTL:     0,
		}

		st := store.New()
		c := simCollector(t, backend, modules, cfg, st)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// A down interface is never read, so its blocked links are counted from the
		// cache: sweep once while staging so the cache knows swp1's 8 links.
		c.setMode("swp1", model.ModeStaging)
		if _, err := c.newTransport(); err != nil {
			t.Fatalf("newTransport: %v", err)
		}
		c.sweep(ctx, false)
		c.setMode("swp1", model.ModeDown)
		cleared, err := c.Clear(ctx, model.ClearScope{Interfaces: []string{"swp1"}})
		if err != nil {
			t.Fatalf("Clear: %v", err)
		}
		if cleared != 0 {
			t.Fatalf("cleared = %d, want 0 (interface is down)", cleared)
		}

		var job *model.Job
		for _, j := range c.jobsReg.Snapshot() {
			if j.Kind == model.OpClearCounters {
				jj := j
				job = &jj
				break
			}
		}
		if job == nil {
			t.Fatal("no clear-counters job recorded")
		}
		if job.State != model.OpBlocked {
			t.Errorf("job state = %q, want blocked", job.State)
		}
		if job.Counts.Total != 8 || job.Counts.Blocked != 8 || job.Counts.Succeeded != 0 {
			t.Errorf("counts = %+v, want total 8 blocked 8 succeeded 0", job.Counts)
		}
	})
}

// TestOnDemandTelemetryBlockedOnDown verifies an on-demand telemetry job over a
// down interface records that interface's links as blocked (planned from what
// its worker knew) and still reads the others, with Total reconciled.
func TestOnDemandTelemetryBlockedOnDown(t *testing.T) {
	forEachSimBackend(t, func(t *testing.T, backend string) {
		modules := "0:CFZ8D8S2M12BA1HW,1:CFZ4D4S1M12EA1OR"

		cfg := &config.Config{
			Sides:        []string{"Media", "Host"},
			Targets:      []string{"Local", "Remote"},
			ModuleRange:  "0-1",
			Concurrency:  4,
			Attempts:     3,
			OpTimeout:    15 * time.Second,
			PollInterval: time.Hour,
			StateTTL:     0,
		}

		st := store.New()
		c := simCollector(t, backend, modules, cfg, st)
		c.setMode("swp1", model.ModeStaging) // module 0: 2 dports × 2 sides × 2 targets
		c.setMode("swp2", model.ModeStaging)
		waitCharacterized(t, c.worker(0))
		waitCharacterized(t, c.worker(1))
		c.setMode("swp1", model.ModeDown)

		job := c.runRoutineNow(context.Background(), model.OpTelemetry)
		got := job.Counts.Succeeded + job.Counts.Failed + job.Counts.Blocked
		if got != job.Counts.Total || job.Counts.Total != 16 {
			t.Errorf("ok=%d + fail=%d + blocked=%d = %d, want total 16",
				job.Counts.Succeeded, job.Counts.Failed, job.Counts.Blocked, got)
		}
		if job.Counts.Blocked != 8 || job.Counts.Succeeded != 8 {
			t.Errorf("blocked = %d succeeded = %d, want swp1's 8 blocked and swp2's 8 read", job.Counts.Blocked, job.Counts.Succeeded)
		}
		if r := job.PerInterface["swp1"]; r.Blocked != 8 || !strings.Contains(r.LastReason, "down") {
			t.Errorf("swp1 = %+v, want 8 blocked naming mode down", r)
		}
	})
}

// TestClearPerInterface confirms a user job records a per-interface breakdown:
// a down interface is blocked with its mode as the reason, and an allowed one
// succeeds, each with its own planned count.
func TestClearPerInterface(t *testing.T) {
	forEachSimBackend(t, func(t *testing.T, backend string) {
		modules := "0:CFZ8D8S2M12BA1HW,1:CFZ4D4S1M12EA1OR"

		cfg := &config.Config{
			Sides:        []string{"Media", "Host"},
			Targets:      []string{"Local", "Remote"},
			ModuleRange:  "0-1",
			Concurrency:  4,
			Attempts:     3,
			OpTimeout:    15 * time.Second,
			PollInterval: time.Second,
			StateTTL:     0,
		}
		c := simCollector(t, backend, modules, cfg, store.New())

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// A down interface is never read, so its blocked links are counted from the
		// cache: sweep once while staging so the cache knows swp1's 8 links.
		c.setMode("swp1", model.ModeStaging)
		if _, err := c.newTransport(); err != nil {
			t.Fatalf("newTransport: %v", err)
		}
		c.sweep(ctx, false)
		c.setMode("swp1", model.ModeDown)
		if _, err := c.Clear(ctx, model.ClearScope{Interfaces: []string{"swp1", "swp2"}}); err != nil {
			t.Fatalf("Clear: %v", err)
		}

		var job *model.Job
		for _, j := range c.jobsReg.Snapshot() {
			if j.Kind == model.OpClearCounters {
				jj := j
				job = &jj
				break
			}
		}
		if job == nil {
			t.Fatal("no clear-counters job recorded")
		}
		sw1, sw2 := job.PerInterface["swp1"], job.PerInterface["swp2"]
		if sw1.Planned != 8 || sw1.Blocked != 8 || sw1.Succeeded != 0 || !strings.Contains(sw1.LastReason, "down") {
			t.Errorf("swp1 = %+v, want planned 8, blocked 8, reason naming mode down", sw1)
		}
		if sw2.Planned != 8 || sw2.Succeeded != 8 || sw2.Blocked != 0 || sw2.LastReason != "" {
			t.Errorf("swp2 = %+v, want planned 8, succeeded 8, no reason", sw2)
		}
		// The per-interface view and the job totals agree.
		if job.Counts.Blocked != sw1.Blocked+sw2.Blocked || job.Counts.Succeeded != sw1.Succeeded+sw2.Succeeded {
			t.Errorf("job counts %+v disagree with per-interface %+v / %+v", job.Counts, sw1, sw2)
		}
	})
}

// checkSimCollector builds a collector on the named simulated backend with
// modules 0-2 in range, where module 2 (swp3) is an empty cage. before hooks
// run before the workers start.
func checkSimCollector(t *testing.T, backend string, before ...func(*Collector)) (*Collector, *store.Store, registerTransport) {
	t.Helper()
	modules := "0:CFZ8D8S2M12BA1HW,1:CFZ4D4S1M12EA1OR"
	cfg := &config.Config{
		Sides:         []string{"Media", "Host"},
		Targets:       []string{"Local", "Remote"},
		ModuleRange:   "0-2",
		Concurrency:   4,
		Attempts:      3,
		OpTimeout:     15 * time.Second,
		PollInterval:  time.Second,
		ProbeInterval: time.Minute,
		StateTTL:      time.Hour,
	}
	st := store.New()
	c := simCollector(t, backend, modules, cfg, st, before...)
	tp, err := c.newTransport()
	if err != nil {
		t.Fatalf("newTransport: %v", err)
	}
	return c, st, tp
}

// latestJob returns the newest job of kind, or nil.
func latestJob(c *Collector, kind model.OpKind) *model.Job {
	var out *model.Job
	for _, j := range c.jobsReg.Snapshot() {
		if j.Kind == kind && (out == nil || j.ID > out.ID) {
			jj := j
			out = &jj
		}
	}
	return out
}

// TestSweepChecksModulesInPlace confirms the sweep checks each allowed module
// before working it: a down interface is never read, an empty cage is
// characterized as absent with a placeholder row, and a freshly characterized
// ready module has its firmware captured by its worker, outside the sweep's
// job.
func TestSweepChecksModulesInPlace(t *testing.T) {
	forEachSimBackend(t, func(t *testing.T, backend string) {
		// swp1 must be down before its worker's first check, so record the
		// mode before the workers start.
		c, st, _ := checkSimCollector(t, backend, func(c *Collector) {
			c.state.SetMode("swp1", model.ModeDown)
		})
		c.setMode("swp2", model.ModeStaging)
		c.setMode("swp3", model.ModeStaging)
		c.sweep(context.Background(), false)

		if ls, ok := c.state.Get("swp1"); ok && ls.Inventory.Probed {
			t.Errorf("swp1 is down but was characterized: %+v", ls.Inventory)
		}
		if sw2, ok := c.state.Get("swp2"); !ok || !sw2.Inventory.Present || !sw2.Inventory.IsCredo {
			t.Errorf("swp2 = %+v (ok=%v), want characterized present credo", sw2.Inventory, ok)
		}
		if sw3, ok := c.state.Get("swp3"); !ok || !sw3.Inventory.Probed || sw3.Inventory.Present {
			t.Errorf("swp3 = %+v (ok=%v), want characterized absent", sw3.Inventory, ok)
		}

		var swp1Down, swp2Links, swp3Status int
		for _, s := range st.Snapshot() {
			switch {
			case s.Interface == "swp1" && s.Status == string(model.ModeDown):
				swp1Down++
			case s.Interface == "swp1":
				t.Errorf("down swp1 has a telemetry sample: %+v", s)
			case s.Interface == "swp2" && s.Status == "":
				swp2Links++
			case s.Interface == "swp3" && s.Status == string(model.ModuleAbsent):
				swp3Status++
			}
		}
		if swp1Down != 1 || swp2Links != 8 || swp3Status != 1 {
			t.Errorf("swp1 down placeholders = %d, swp2 links = %d, swp3 absent placeholders = %d, want 1, 8 and 1",
				swp1Down, swp2Links, swp3Status)
		}

		sweep := latestJob(c, model.OpTelemetry)
		if sweep == nil || sweep.Counts.Succeeded != 8 || sweep.Counts.Blocked != 1 || sweep.Counts.Total != 9 {
			t.Fatalf("sweep = %+v, want swp2's 8 links read and down swp1 blocked as one link", sweep)
		}
		// Firmware is captured by swp2's worker when it characterizes the ready
		// module, not by the sweep: it is in the store, and the job log says
		// nothing about it.
		fw := st.FirmwareSnapshot()
		if len(fw) == 0 {
			t.Error("no firmware stored for the freshly characterized swp2")
		}
		if strings.Contains(sweep.Stdout, "firmware") {
			t.Errorf("sweep log = %q, want no firmware lines (capture is the worker's)", sweep.Stdout)
		}

		// A second sweep within the identity TTL: the worker re-reads nothing and
		// the firmware readings are untouched.
		c.sweep(context.Background(), false)
		stamps := func(fws []model.FirmwareSample) map[string]time.Time {
			out := map[string]time.Time{}
			for _, f := range fws {
				out[fmt.Sprintf("%s/%s/%d", f.Interface, f.Target, f.Module)] = f.UpdatedAt
			}
			return out
		}
		if before, after := stamps(fw), stamps(st.FirmwareSnapshot()); !maps.Equal(before, after) {
			t.Errorf("firmware after a second sweep = %v, want the first capture unchanged %v", after, before)
		}
	})
}

// TestClearNamedAbsentInterfaceFails confirms a user clear naming an empty cage
// fails fast with the reason instead of silently doing nothing.
func TestClearNamedAbsentInterfaceFails(t *testing.T) {
	forEachSimBackend(t, func(t *testing.T, backend string) {
		c, _, _ := checkSimCollector(t, backend)
		c.setMode("swp3", model.ModeStaging)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		n, err := c.Clear(ctx, model.ClearScope{Interface: "swp3"})
		if err == nil || !strings.Contains(err.Error(), "absent") || n != 0 {
			t.Fatalf("Clear(swp3) = (%d, %v), want 0 links and an absent error", n, err)
		}
		clear := latestJob(c, model.OpClearCounters)
		if clear == nil || clear.State != model.OpFailed || clear.Counts.Failed != 1 {
			t.Errorf("clear job = %+v, want failed with one failed unit", clear)
		}
	})
}

// TestDefaultModeObservesButDoesNotCollect verifies a fresh collector's
// interfaces (provisioning) are characterized by their workers -- inventory
// fills in -- while telemetry shows only a provisioning placeholder per
// interface because no periodic routine runs there; an on-demand read is still
// accepted.
func TestDefaultModeObservesButDoesNotCollect(t *testing.T) {
	forEachSimBackend(t, func(t *testing.T, backend string) {
		c, st, _ := checkSimCollector(t, backend)
		deadline := time.Now().Add(20 * time.Second)
		for _, m := range []int{0, 1, 2} {
			for {
				if ls, ok := c.state.Get(c.ifaceName(m)); ok && ls.Inventory.Probed {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("%s not characterized by its worker", c.ifaceName(m))
				}
				time.Sleep(20 * time.Millisecond)
			}
		}
		for _, iface := range []string{"swp1", "swp2", "swp3"} {
			ls, _ := c.state.Get(iface)
			if ls.Mode != model.ModeProvisioning || !ls.Inventory.Probed {
				t.Errorf("%s = mode %s probed %v, want provisioning and characterized", iface, ls.Mode, ls.Inventory.Probed)
			}
			if !ls.Telemetry.At.IsZero() {
				t.Errorf("%s had a periodic telemetry routine in provisioning", iface)
			}
		}
		rows := st.Snapshot()
		if len(rows) != 3 {
			t.Fatalf("store has %d samples, want 3 provisioning placeholders: %+v", len(rows), rows)
		}
		for _, s := range rows {
			if s.Status != string(model.ModeProvisioning) {
				t.Errorf("%s status = %q, want provisioning placeholder", s.Interface, s.Status)
			}
		}
		// An operator can still read on demand.
		job := c.runRoutineNow(context.Background(), model.OpTelemetry)
		if job.Counts.Succeeded != 16 {
			t.Errorf("on-demand telemetry in provisioning = %+v, want 16 links read", job.Counts)
		}
	})
}

// TestRegisterCandidates confirms every module in the range is listed in the
// link-state view, in the default provisioning mode, before any sweep runs.
func TestRegisterCandidates(t *testing.T) {
	c := New(&config.Config{ModuleRange: "0-3"}, store.New())
	c.registerInterfaces()

	got := c.state.Snapshot(model.OpScope{})
	want := []string{"swp1", "swp2", "swp3", "swp4"}
	if len(got) != len(want) {
		t.Fatalf("snapshot has %d interfaces, want %v", len(got), want)
	}
	for i, ls := range got {
		if ls.Interface != want[i] {
			t.Errorf("interface[%d] = %q, want %q", i, ls.Interface, want[i])
		}
		if ls.Mode != model.ModeProvisioning {
			t.Errorf("%s mode = %q, want provisioning", ls.Interface, ls.Mode)
		}
		if ls.Inventory.Probed {
			t.Errorf("%s is probed before any sweep", ls.Interface)
		}
	}
}

// TestSweepFailureKeptPerInterface injects a simulator fault on module 1 (swp2)
// between sweeps and confirms the finished telemetry job attributes the
// failures to swp2 alone, drops the healthy swp1, and that the next sweep after
// the fault clears records no problems.
func TestSweepFailureKeptPerInterface(t *testing.T) {
	forEachSimBackend(t, func(t *testing.T, backend string) {
		modules := "0:CFZ8D8S2M12BA1HW,1:CFZ4D4S1M12EA1OR"
		failFile := filepath.Join(t.TempDir(), "fail")
		t.Setenv("CREDO_SIM_FAIL_FILE", failFile)

		cfg := &config.Config{
			Sides:        []string{"Media", "Host"},
			Targets:      []string{"Local", "Remote"},
			ModuleRange:  "0-1",
			Concurrency:  4,
			Attempts:     1,
			OpTimeout:    15 * time.Second,
			PollInterval: time.Second,
			// Trust identity and state across sweeps so the fault hits the telemetry
			// reads, not the module check (a failed check plans nothing and so records
			// no failures).
			ProbeInterval: time.Hour,
			StateTTL:      time.Hour,
		}
		c := simCollector(t, backend, modules, cfg, store.New())
		c.cable.errHold = 200 * time.Millisecond // keep the recovery wait short
		c.setMode("swp1", model.ModeStaging)
		c.setMode("swp2", model.ModeStaging)
		if _, err := c.newTransport(); err != nil {
			t.Fatalf("newTransport: %v", err)
		}

		lastSweep := func() model.Job {
			t.Helper()
			var last model.Job
			for _, j := range c.jobsReg.Snapshot() {
				if j.Kind == model.OpTelemetry && j.ID > last.ID {
					last = j
				}
			}
			if last.ID == 0 {
				t.Fatal("no telemetry-sweep job recorded")
			}
			return last
		}

		c.sweep(context.Background(), false)
		if j := lastSweep(); j.Counts.Failed != 0 || j.Counts.Succeeded != 16 {
			t.Fatalf("healthy sweep: counts %+v, want 16 read and no failures", j.Counts)
		}

		if err := os.WriteFile(failFile, []byte("1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		c.sweep(context.Background(), false)
		j := lastSweep()
		if j.Counts.Succeeded != 8 || j.Counts.Failed != 8 {
			t.Errorf("faulted sweep counts = %+v, want 8 succeeded (swp1) and 8 failed (swp2)", j.Counts)
		}
		r, ok := j.PerInterface["swp2"]
		if !ok || r.Planned != 8 || r.Failed != 8 || r.Succeeded != 0 {
			t.Errorf("swp2 = %+v (kept=%v), want planned 8, failed 8", r, ok)
		}
		if !strings.Contains(r.LastReason, "simulated failure") {
			t.Errorf("swp2 reason = %q, want the simulator's error", r.LastReason)
		}

		if err := os.Remove(failFile); err != nil {
			t.Fatal(err)
		}
		// The transport failures expired swp2's identity and its re-read failed
		// too, so the worker holds the error (a short hold in this test) and
		// sweeps record the module unreadable until the hold lapses and the next
		// check sees it answering again. Wait that out.
		waitFor(t, func() bool {
			c.sweep(context.Background(), false)
			j := lastSweep()
			return j.Counts.Failed == 0 && j.Counts.Succeeded == 16
		})
		c.sweep(context.Background(), false)
		if j := lastSweep(); j.Counts.Failed != 0 || j.Counts.Succeeded != 16 {
			t.Errorf("recovered sweep: counts %+v, want 16 succeeded", j.Counts)
		}
	})
}

// TestSweepContinuesPastUserHeldInterface confirms a user task occupying one
// interface's worker holds off only that interface's sweep: the other interface
// is read and published while the sweep waits, and the held interface is read
// once the user task finishes. It runs at Concurrency 1 to show a module queued
// behind a user task holds no slot.
func TestSweepContinuesPastUserHeldInterface(t *testing.T) {
	forEachSimBackend(t, func(t *testing.T, backend string) {
		modules := "0:CFZ8D8S2M12BA1HW,1:CFZ4D4S1M12EA1OR"

		cfg := &config.Config{
			Sides:        []string{"Media", "Host"},
			Targets:      []string{"Local", "Remote"},
			ModuleRange:  "0-1",
			Concurrency:  1,
			Attempts:     3,
			OpTimeout:    15 * time.Second,
			PollInterval: time.Second,
			StateTTL:     0,
		}

		st := store.New()
		c := simCollector(t, backend, modules, cfg, st)
		c.setMode("swp1", model.ModeStaging)
		c.setMode("swp2", model.ModeStaging)
		if _, err := c.newTransport(); err != nil {
			t.Fatalf("newTransport: %v", err)
		}

		started, release := holdTask(t, c, 0, 0)
		<-started
		done := make(chan struct{})
		go func() {
			c.sweep(context.Background(), false)
			close(done)
		}()

		// Telemetry rows only: a placeholder (status set) is not a read.
		ifaces := func() map[string]int {
			out := map[string]int{}
			for _, s := range st.Snapshot() {
				if s.Status == "" {
					out[s.Interface]++
				}
			}
			return out
		}
		deadline := time.Now().Add(30 * time.Second)
		for ifaces()["swp2"] == 0 {
			if time.Now().After(deadline) {
				release()
				t.Fatal("swp2 was not swept while swp1 was held by a user job")
			}
			time.Sleep(10 * time.Millisecond)
		}
		if n := ifaces()["swp1"]; n != 0 {
			t.Errorf("swp1 has %d telemetry samples while held by a user job, want 0", n)
		}
		select {
		case <-done:
			t.Fatal("sweep finished while swp1 was still held")
		default:
		}

		release()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Fatal("sweep did not finish after swp1 was released")
		}
		const want = (2 + 2) * 2 * 2
		if n := len(st.Snapshot()); n != want {
			t.Errorf("store has %d samples, want %d", n, want)
		}
	})
}

// TestConcurrencyOneCollision runs a telemetry sweep, an event-log capture and a
// user clear at the same time with a single daemon-wide op slot, the tightest
// the op-slot semaphore can be set. Everything must finish — a task waits only
// on the op slot, never on another lock — and the jobs' transactions, which
// share one counted transport, must never overlap.
func TestConcurrencyOneCollision(t *testing.T) {
	forEachSimBackend(t, func(t *testing.T, backend string) {
		modules := "0:CFZ8D8S2M12BA1HW,1:CFZ4D4S1M12EA1OR,2:CFZ4D4S1M12EA1OR"
		cfg := &config.Config{
			Sides:            []string{"Media", "Host"},
			Targets:          []string{"Local", "Remote"},
			ModuleRange:      "0-2",
			Concurrency:      1,
			Attempts:         3,
			OpTimeout:        15 * time.Second,
			PollInterval:     time.Second,
			EventLogCount:    3,
			EventLogInterval: time.Minute,
			ProbeInterval:    time.Minute,
			StateTTL:         time.Hour,
			JobHistory:       16,
		}
		c := simCollector(t, backend, modules, cfg, store.New())
		for _, iface := range []string{"swp1", "swp2", "swp3"} {
			c.setMode(iface, model.ModeStaging)
		}
		tp, err := c.newTransport()
		if err != nil {
			t.Fatalf("newTransport: %v", err)
		}
		ct := &countingTransport{registerTransport: tp}
		c.useTransport(ct)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		done := make(chan string, 3)
		go func() { c.sweep(ctx, false); done <- "sweep" }()
		go func() { c.captureEventLogs(ctx, false); done <- "event-log" }()
		go func() {
			if _, err := c.Clear(ctx, model.ClearScope{Interfaces: []string{"swp1", "swp2"}}); err != nil {
				t.Errorf("Clear: %v", err)
			}
			done <- "clear"
		}()

		deadline := time.After(60 * time.Second)
		for i := 0; i < 3; i++ {
			select {
			case <-done:
			case <-deadline:
				t.Fatalf("only %d of 3 jobs finished with Concurrency=1: deadlock or stall", i)
			}
		}
		if peak, begun := ct.stats(); peak != 1 || begun == 0 {
			t.Errorf("background transactions: peak in-flight = %d, begun = %d; want peak 1", peak, begun)
		}
		if sweep := latestJob(c, model.OpTelemetry); sweep == nil || sweep.Counts.Succeeded != sweep.Counts.Total {
			t.Errorf("sweep = %+v, want every planned link read", sweep)
		}
	})
}
