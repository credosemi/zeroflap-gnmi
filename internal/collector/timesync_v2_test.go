package collector

import (
	"context"
	"encoding/binary"
	"testing"
	"time"

	"github.com/credosemi/zf-gnmi/internal/config"
	"github.com/credosemi/zf-gnmi/internal/model"
	"github.com/credosemi/zf-gnmi/internal/store"
)

func TestSetModuleTimeCommandLayout(t *testing.T) {
	f := newFakeTransport()
	f.v2 = true
	ns := int64(1_700_000_000_123_456_789)
	if err := newModuleSession(f, 0, cableInfo{tlmVersion: 2}).setModuleTimeOnce(context.Background(), setTimeAllRemote, ns); err != nil {
		t.Fatalf("setModuleTimeOnce: %v", err)
	}
	c := f.lastCmd
	if got := int(c[0])<<8 | int(c[1]); got != cmdSetTimeV2 {
		t.Errorf("CMDID = %#04x, want %#04x", got, cmdSetTimeV2)
	}
	if c[4] != 0x0A {
		t.Errorf("CMD length = %d, want 10", c[4])
	}
	if got := int64(binary.BigEndian.Uint64(c[8:16])); got != ns {
		t.Errorf("time = %d, want %d (s64 ns, big-endian at reg 136)", got, ns)
	}
	if c[16] != 0 || c[17] != setTimeAllRemote {
		t.Errorf("is_increment/target = %d/%d, want 0/%d", c[16], c[17], setTimeAllRemote)
	}
	// The check-code (reg 133) is computed over the command with itself zeroed.
	cp := append([]byte(nil), c[:18]...)
	cp[5] = 0
	if byte(chkcode(cp, false)) != c[5] {
		t.Errorf("check-code %#02x does not match the command", c[5])
	}
}

func TestRemoteFwInfoUsesDialect(t *testing.T) {
	ctx := context.Background()

	v2 := newFakeTransport()
	v2.v2 = true
	_, _ = newModuleSession(v2, 0, cableInfo{tlmVersion: 2}).fwInfoOnce(ctx, true, 3)
	if got := int(v2.lastCmd[0])<<8 | int(v2.lastCmd[1]); got != cmdRemoteFwInfoV2 {
		t.Errorf("2.x remote fw info CMDID = %#04x, want %#04x", got, cmdRemoteFwInfoV2)
	}
	if v2.lastCmd[4] != 1 || v2.lastCmd[8] != 3 {
		t.Errorf("2.x remote fw info len/dport = %d/%d, want 1/3", v2.lastCmd[4], v2.lastCmd[8])
	}

	v1 := newFakeTransport()
	_, _ = newModuleSession(v1, 0, cableInfo{tlmVersion: 1}).fwInfoOnce(ctx, true, 3)
	if got := int(v1.lastCmd[0])<<8 | int(v1.lastCmd[1]); got != 0x8100|3<<12 {
		t.Errorf("1.x remote fw info CMDID = %#04x, want %#04x (dport in the CMDID)", got, 0x8100|3<<12)
	}

	local := newFakeTransport()
	local.v2 = true
	_, _ = newModuleSession(local, 0, cableInfo{tlmVersion: 2}).fwInfoOnce(ctx, false, 0)
	if got := int(local.lastCmd[0])<<8 | int(local.lastCmd[1]); got != 0x0100 {
		t.Errorf("local fw info CMDID = %#04x, want 0x0100 in both dialects", got)
	}
}

// timeSyncCollector builds a collector over one ZeroFlap module (module 0 = swp1)
// promoted to staging, polling both targets. Its periodic time sync is
// disabled, so a test's on-demand sync is the only one that runs.
func timeSyncCollector(t *testing.T) *Collector {
	t.Helper()
	c := New(&config.Config{
		Sides:            []string{"Media", "Host"},
		Targets:          []string{"Local", "Remote"},
		ModuleRange:      "0-0",
		Concurrency:      1,
		Attempts:         1,
		OpTimeout:        5 * time.Second,
		TimeSyncInterval: time.Hour,
		StateTTL:         time.Hour,
	}, store.New())
	c.SetSchedule("time-sync", false)
	c.setMode("swp1", model.ModeStaging)
	return c
}

func syncJob(t *testing.T, c *Collector) model.Job {
	t.Helper()
	for _, j := range c.jobsReg.Snapshot() {
		if j.Kind == model.OpSyncTime {
			return j
		}
	}
	t.Fatal("no time-sync job recorded")
	return model.Job{}
}

func TestBackgroundTimeSyncV2IsOneCommandPerModule(t *testing.T) {
	f := newFakeTransport()
	f.v2 = true
	f.setCable("CREDO", "CFZ8D8S2M12BA1HW")
	f.setVersions(2, 1)
	c := timeSyncCollector(t)
	c.useTransport(f)

	c.syncTimes(context.Background(), false)

	var setTimes, syncTimes int
	for _, id := range f.cmds {
		switch id {
		case cmdSetTimeV2:
			setTimes++
		case cmdSyncTimeV1:
			syncTimes++
		}
	}
	if setTimes != 1 || syncTimes != 0 {
		t.Errorf("SET_MODULE_TIME = %d, 0x8011 = %d; want 1 and 0", setTimes, syncTimes)
	}
	if f.lastCmd[17] != setTimeAllRemote {
		t.Errorf("target = %d, want local + all remotes (%d) with the Remote target polled", f.lastCmd[17], setTimeAllRemote)
	}
	if j := syncJob(t, c); j.Counts.Total != 1 || j.Counts.Succeeded != 1 {
		t.Errorf("job counts = %+v, want 1 planned and succeeded", j.Counts)
	}
}

func TestBackgroundTimeSyncV1IsPerLink(t *testing.T) {
	f := newFakeTransport()
	f.setCable("CREDO", "CFZ8D8S2M12BA1HW") // 2 dports, straight cable
	c := timeSyncCollector(t)
	c.useTransport(f)

	c.syncTimes(context.Background(), false)

	var syncTimes int
	for _, id := range f.cmds {
		if id == cmdSyncTimeV1 {
			syncTimes++
		}
		if id == cmdSetTimeV2 {
			t.Fatal("a 1.x module must never get SET_MODULE_TIME")
		}
	}
	// Local dport 0 + one remote representative = 2 links.
	if syncTimes != 2 {
		t.Errorf("0x8011 commands = %d, want 2 (local + one far end)", syncTimes)
	}
}

func TestBackgroundTimeSyncV2LocalOnlyTarget(t *testing.T) {
	f := newFakeTransport()
	f.v2 = true
	f.setCable("CREDO", "CFZ8D8S2M12BA1HW")
	f.setVersions(2, 1)
	c := timeSyncCollector(t)
	c.useTransport(f)
	c.cfg.Targets = []string{"Local"}

	c.syncTimes(context.Background(), false)

	if f.lastCmd[17] != setTimeLocal {
		t.Errorf("target = %d, want local only (%d) when remotes are not polled", f.lastCmd[17], setTimeLocal)
	}
}
