package collector

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/credosemi/zf-gnmi/internal/config"
	"github.com/credosemi/zf-gnmi/internal/model"
	"github.com/credosemi/zf-gnmi/internal/store"
)

func TestASDV2CommandLayout(t *testing.T) {
	ctx := context.Background()
	f := newFakeTransport()
	f.v2 = true
	sess := newModuleSession(f, 0, cableInfo{tlmVersion: 2})

	got, err := sess.asdWrite(ctx, 0x1011, model.ASDEnabled)
	if err != nil || got != model.ASDEnabled {
		t.Fatalf("asdWrite = %q, %v; want enabled", got, err)
	}
	c := f.lastCmd
	if id := int(c[0])<<8 | int(c[1]); id != cmdAutoShutdownV2 {
		t.Errorf("CMDID = %#04x, want %#04x", id, cmdAutoShutdownV2)
	}
	if c[4] != 2 || c[8] != asdOpConfigure || c[9] != 1 {
		t.Errorf("LPL len/op/control = %d/%d/%d, want 2/1/1", c[4], c[8], c[9])
	}
	if !f.mod.AutoShutdown {
		t.Error("module setting not enabled")
	}
	for _, id := range f.cmds {
		if id == cmdEnterPassword {
			t.Error("a 2.x module must not get Enter Password for auto-shutdown")
		}
	}

	got, err = sess.asdRead(ctx)
	if err != nil || got != model.ASDEnabled {
		t.Fatalf("asdRead = %q, %v; want enabled", got, err)
	}
	if f.lastCmd[8] != asdOpRetrieve {
		t.Errorf("read op = %d, want retrieve (0)", f.lastCmd[8])
	}
}

func TestASDV2Unsupported(t *testing.T) {
	f := newFakeTransport()
	f.v2 = true
	f.mod.NoAutoShutdown = true
	got, err := newModuleSession(f, 0, cableInfo{tlmVersion: 2}).asdRead(context.Background())
	if !errors.Is(err, errASDUnsupported) || got != model.ASDUnsupported {
		t.Fatalf("asdRead = %q, %v; want unsupported", got, err)
	}
}

func TestASDV1PasswordThenControlBit(t *testing.T) {
	ctx := context.Background()
	f := newFakeTransport()
	f.lower[asdControlReg] = 0xA0 // reserved bits that must survive
	sess := newModuleSession(f, 0, cableInfo{tlmVersion: 1})

	got, err := sess.asdWrite(ctx, 0x1011, model.ASDEnabled)
	if err != nil || got != model.ASDEnabled {
		t.Fatalf("asdWrite enable = %q, %v", got, err)
	}
	if f.lower[asdControlReg] != 0xA1 {
		t.Errorf("byte 65 = %#02x, want 0xa1 (bit 0 set, other bits kept)", f.lower[asdControlReg])
	}
	if len(f.cmds) == 0 || f.cmds[0] != cmdEnterPassword {
		t.Errorf("CDB commands = %#04x, want Enter Password first", f.cmds)
	}
	if pw := f.lastCmd[8:12]; pw[0] != 0 || pw[1] != 0 || pw[2] != 0x10 || pw[3] != 0x11 {
		t.Errorf("password payload = % x, want 00 00 10 11", pw)
	}

	got, err = sess.asdWrite(ctx, 0x1011, model.ASDDisabled)
	if err != nil || got != model.ASDDisabled {
		t.Fatalf("asdWrite disable = %q, %v", got, err)
	}
	if f.lower[asdControlReg] != 0xA0 {
		t.Errorf("byte 65 = %#02x, want 0xa0", f.lower[asdControlReg])
	}
}

// fakeV1Writer stands in for a transport that refuses plain writes but runs
// the 1.x sequence as one operation (SONiC, EOS cmisReg).
type fakeV1Writer struct {
	*fakeTransport
	calls  int
	pw     []byte
	enable bool
}

func (w *fakeV1Writer) write(context.Context, int, int, int, []byte) error {
	return &transportError{"standalone writes are not supported"}
}

func (w *fakeV1Writer) asdV1Write(_ context.Context, _ int, pw []byte, enable bool) (byte, error) {
	w.calls++
	w.pw, w.enable = pw, enable
	b := asdControlByte(w.lower[asdControlReg], enable)
	w.lower[asdControlReg] = b
	return b, nil
}

func TestASDV1UsesTransportSequence(t *testing.T) {
	w := &fakeV1Writer{fakeTransport: newFakeTransport()}
	got, err := newModuleSession(w, 0, cableInfo{tlmVersion: 1}).asdWrite(context.Background(), 0x1011, model.ASDEnabled)
	if err != nil || got != model.ASDEnabled {
		t.Fatalf("asdWrite = %q, %v", got, err)
	}
	if w.calls != 1 || !w.enable {
		t.Fatalf("asdV1Write calls = %d enable = %v, want 1 call enabling", w.calls, w.enable)
	}
	if id := int(w.pw[0])<<8 | int(w.pw[1]); id != cmdEnterPassword {
		t.Errorf("password command CMDID = %#04x, want Enter Password", id)
	}
}

// asdCollector builds a one-module collector (swp1, staging) whose periodic
// auto-shutdown routine is disabled, so a test's on-demand runs are the only
// ones.
func asdCollector(t *testing.T, f *fakeTransport) *Collector {
	t.Helper()
	c := New(&config.Config{
		Sides:                []string{"Media", "Host"},
		Targets:              []string{"Local", "Remote"},
		ModuleRange:          "0-0",
		Concurrency:          1,
		Attempts:             1,
		OpTimeout:            5 * time.Second,
		AutoShutdownInterval: time.Hour,
		AutoShutdownDefault:  "disabled",
		FirmwarePassword:     0x1011,
		StateTTL:             time.Hour,
	}, store.New())
	c.SetSchedule("auto-shutdown", false)
	c.useTransport(f)
	c.setMode("swp1", model.ModeStaging)
	return c
}

func TestASDRoutineReappliesAfterReset(t *testing.T) {
	ctx := context.Background()
	f := newFakeTransport()
	f.v2 = true
	f.setCable("CREDO", "CFZ8D8S2M12BA1HW")
	f.setVersions(2, 1)
	c := asdCollector(t, f)
	c.state.SetAutoShutdown("swp1", model.ASDEnabled)

	if j := c.runRoutineNow(ctx, model.OpAutoShutdown); j.State != model.OpCompleted {
		t.Fatalf("job = %+v, want completed", j)
	}
	if !f.mod.AutoShutdown || f.mod.ASDConfigCount != 1 {
		t.Fatalf("module enabled = %v after %d configures, want enabled after 1", f.mod.AutoShutdown, f.mod.ASDConfigCount)
	}
	if ls, _ := c.state.Get("swp1"); ls.AutoShutdownActual != model.ASDEnabled || ls.AutoShutdown != model.ASDEnabled {
		t.Errorf("link state desired/actual = %q/%q, want enabled/enabled", ls.AutoShutdown, ls.AutoShutdownActual)
	}

	// Already as desired: read only, no write.
	c.runRoutineNow(ctx, model.OpAutoShutdown)
	if f.mod.ASDConfigCount != 1 {
		t.Errorf("configures = %d, want no rewrite of a matching setting", f.mod.ASDConfigCount)
	}

	// A reset forgets it; the next run puts it back.
	f.mod.HardReset()
	c.runRoutineNow(ctx, model.OpAutoShutdown)
	if !f.mod.AutoShutdown || f.mod.ASDConfigCount != 2 {
		t.Errorf("after reset: enabled = %v, configures = %d; want re-enabled by a second configure", f.mod.AutoShutdown, f.mod.ASDConfigCount)
	}
}

func TestASDRoutineUnsupported(t *testing.T) {
	ctx := context.Background()
	f := newFakeTransport()
	f.v2 = true
	f.mod.NoAutoShutdown = true
	f.setCable("CREDO", "CFZ8D8S2M12BA1HW")
	f.setVersions(2, 1)
	c := asdCollector(t, f)

	if j := c.runRoutineNow(ctx, model.OpAutoShutdown); j.State != model.OpCompleted {
		t.Errorf("desired disabled on an unsupported module: job %s, want completed", j.State)
	}
	if ls, _ := c.state.Get("swp1"); ls.AutoShutdownActual != model.ASDUnsupported {
		t.Errorf("actual = %q, want unsupported", ls.AutoShutdownActual)
	}

	c.state.SetAutoShutdown("swp1", model.ASDEnabled)
	if j := c.runRoutineNow(ctx, model.OpAutoShutdown); j.State != model.OpFailed {
		t.Errorf("desired enabled on an unsupported module: job %s, want failed", j.State)
	}
}

// An operator's set is applied even with the auto-shutdown schedule disabled,
// and only once: the schedule stays off afterwards.
func TestASDSetAppliesWithScheduleDisabled(t *testing.T) {
	f := newFakeTransport()
	f.v2 = true
	f.setCable("CREDO", "CFZ8D8S2M12BA1HW")
	f.setVersions(2, 1)
	c := asdCollector(t, f) // schedule disabled

	c.SetAutoShutdown([]string{"swp1"}, model.ASDEnabled)
	waitFor(t, func() bool {
		ls, _ := c.state.Get("swp1")
		return ls.AutoShutdownActual == model.ASDEnabled
	})
	f.mu.Lock()
	enabled, n := f.mod.AutoShutdown, f.mod.ASDConfigCount
	f.mod.AutoShutdown = false // as a reset would
	f.mu.Unlock()
	if !enabled || n != 1 {
		t.Fatalf("module enabled = %v after %d configures, want enabled after 1", enabled, n)
	}

	time.Sleep(4 * loopTick)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.mod.ASDConfigCount != 1 {
		t.Errorf("configures = %d after the forced run, want the disabled schedule to stay off", f.mod.ASDConfigCount)
	}
}

func TestASDNeverTouchesProvisioning(t *testing.T) {
	f := newFakeTransport()
	f.v2 = true
	f.setCable("CREDO", "CFZ8D8S2M12BA1HW")
	f.setVersions(2, 1)
	c := asdCollector(t, f)
	c.setMode("swp1", model.ModeProvisioning)
	c.SetSchedule("auto-shutdown", true)

	id, _ := c.SetAutoShutdown([]string{"swp1"}, model.ASDEnabled)
	waitFor(t, func() bool {
		for _, j := range c.jobsReg.Snapshot() {
			if j.ID == id && j.State.Done() {
				return true
			}
		}
		return false
	})
	time.Sleep(2 * loopTick)
	if f.mod.ASDConfigCount != 0 || f.mod.AutoShutdown {
		t.Fatalf("a provisioning interface's module was written (%d configures)", f.mod.ASDConfigCount)
	}
	if got := c.state.AutoShutdown("swp1"); got != model.ASDEnabled {
		t.Errorf("desired = %q, want enabled recorded for later", got)
	}

	// Promoted, the run-now request applies it without waiting an interval.
	c.setMode("swp1", model.ModeStaging)
	c.workerFor("swp1").asdRunNow()
	waitFor(t, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.mod.AutoShutdown
	})
}
