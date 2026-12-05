package collector

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/credosemi/zf-gnmi/internal/config"
	"github.com/credosemi/zf-gnmi/internal/model"
	"github.com/credosemi/zf-gnmi/internal/store"
)

// simV2Collector builds a collector over the simulator with the given module
// spec (e.g. "0:CFZ8D8S2M12BA1HW@v2,1:CFZ4D4S1M12EA1OR"), promoting swp1/swp2.
func simV2Collector(t *testing.T, modules string) (*Collector, *store.Store, registerTransport) {
	t.Helper()
	tr := simTransport(t, modules)
	st := store.New()
	c := New(&config.Config{
		Sides:            []string{"Media", "Host"},
		Targets:          []string{"Local", "Remote"},
		ModuleRange:      "0-1",
		Concurrency:      4,
		Attempts:         3,
		OpTimeout:        15 * time.Second,
		PollInterval:     time.Second,
		TimeSyncInterval: time.Hour,
		EventLogCount:    3,
		MstDev:           "sim0",
		MlxregBin:        tr.bin,
		StateTTL:         0,
	}, st)
	stopWorkersAtCleanup(t, c)
	c.setMode("swp1", model.ModeStaging)
	c.setMode("swp2", model.ModeStaging)
	tp, err := c.newTransport()
	if err != nil {
		t.Fatalf("newTransport: %v", err)
	}
	return c, st, tp
}

// TestSimMixedFleetSweep sweeps one 2.x and one 1.x cable together: both decode
// fully, and only the 2.x module reports a laser temperature.
func TestSimMixedFleetSweep(t *testing.T) {
	c, st, _ := simV2Collector(t, "0:CFZ8D8S2M12BA1HW@v2,1:CFZ4D4S1M12EA1OR")
	c.sweep(context.Background(), false)

	samples := st.Snapshot()
	if want := (2 + 2) * 2 * 2; len(samples) != want {
		t.Fatalf("samples = %d, want %d", len(samples), want)
	}
	for _, s := range samples {
		tel := s.Telemetry
		if !tel.LinkStatus || tel.SNR == nil || *tel.SNR < 20 || *tel.SNR > 30 {
			t.Errorf("%s dp%d %s/%s: bad shared fields %+v", s.Interface, s.Dport, s.Side, s.Target, tel)
		}
		media := strings.EqualFold(s.Side, "media")
		switch s.Interface {
		case "swp1": // 2.x
			if media && (tel.LaserTemperature == nil || *tel.LaserTemperature < 45) {
				t.Errorf("swp1 %s: laser temperature = %v, want ~52", s.Side, tel.LaserTemperature)
			}
			if media && (tel.MPI == nil || *tel.MPI != 0.65) {
				t.Errorf("swp1 %s: MPI = %v, want 0.65 (2.x u16/1000)", s.Side, tel.MPI)
			}
			if tel.ShuffleDataPathID != nil {
				t.Errorf("swp1: 2.x reported a shuffle data-path id")
			}
		case "swp2": // 1.x
			if tel.LaserTemperature != nil {
				t.Errorf("swp2: 1.x reported a laser temperature")
			}
			if tel.ShuffleDataPathID == nil {
				t.Errorf("swp2: 1.x lost its shuffle data-path id")
			}
		}
	}
}

// TestSimV2ClearResetsCounters guards the false-success clear: a clear on a 2.x
// module must actually zero its link-down counter.
func TestSimV2ClearResetsCounters(t *testing.T) {
	c, st, _ := simV2Collector(t, "0:CFZ8D8S2M12BA1HW@v2,1:CFZ4D4S1M12EA1OR")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if _, err := c.Clear(ctx, model.ClearScope{Interfaces: []string{"swp1", "swp2"}}); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	c.sweep(context.Background(), false)
	for _, s := range st.Snapshot() {
		if s.Telemetry.LinkDownCounter == nil || *s.Telemetry.LinkDownCounter != 0 {
			t.Errorf("%s dp%d %s/%s: link-down counter = %v after clear, want 0",
				s.Interface, s.Dport, s.Side, s.Target, s.Telemetry.LinkDownCounter)
		}
	}
}

// TestSimUnsupportedVersionPlaceholder confirms a module with an unknown
// telemetry version is not polled and shows why.
func TestSimUnsupportedVersionPlaceholder(t *testing.T) {
	c, st, _ := simV2Collector(t, "0:CFZ8D8S2M12BA1HW@v3,1:CFZ4D4S1M12EA1OR")
	c.sweep(context.Background(), false)

	var placeholder bool
	for _, s := range st.Snapshot() {
		if s.Interface != "swp1" {
			continue
		}
		if s.Status != "unsupported-telemetry-version 3" {
			t.Errorf("swp1 row status = %q, want unsupported-telemetry-version 3", s.Status)
		}
		placeholder = true
	}
	if !placeholder {
		t.Error("swp1 (telemetry v3) left no placeholder row")
	}
}

// TestSimElogRev2Capture captures revision-2 event logs: entries carry detail3/4
// and microsecond timestamps.
func TestSimElogRev2Capture(t *testing.T) {
	c, st, _ := simV2Collector(t, "0:CFZ8D8S2M12BA1HW@v2@elog2,1:CFZ4D4S1M12EA1OR")
	c.cfg.EventLogMaxBatches = 8
	c.captureEventLogs(context.Background(), false)

	var rev2, rev1 int
	for _, e := range st.EventSnapshot() {
		switch e.Interface {
		case "swp1":
			rev2++
			if e.Revision != 2 {
				t.Errorf("swp1 uid %d: revision %d, want 2", e.UID, e.Revision)
			}
			if e.EventID == 0x0109 && (e.Detail3 != 42 || e.Detail3Desc != "Frames 42") {
				t.Errorf("swp1 FEC-bin event detail3 = %d (%q), want 42 / Frames 42", e.Detail3, e.Detail3Desc)
			}
		case "swp2":
			rev1++
			if e.Revision != 1 || e.Detail3 != 0 {
				t.Errorf("swp2 uid %d: revision %d detail3 %d, want 1 / 0", e.UID, e.Revision, e.Detail3)
			}
		}
	}
	if rev2 == 0 || rev1 == 0 {
		t.Errorf("captured %d rev-2 and %d rev-1 entries, want both", rev2, rev1)
	}
}
