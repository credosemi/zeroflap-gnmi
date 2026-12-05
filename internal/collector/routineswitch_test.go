package collector

import (
	"testing"
	"time"

	"github.com/credosemi/zf-gnmi/internal/config"
	"github.com/credosemi/zf-gnmi/internal/model"
	"github.com/credosemi/zf-gnmi/internal/store"
)

// waitFor polls cond up to a short deadline so the test does not depend on exact
// goroutine timing.
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("condition not met before deadline")
}

// TestRoutineSwitch verifies the operator's schedule control: every routine is
// listed with its configured cadence, a routine with a zero interval starts
// disabled, and enable/disable by name is honoured by routineEnabled.
func TestRoutineSwitch(t *testing.T) {
	c := New(&config.Config{PollInterval: time.Second, EventLogInterval: 0, TimeSyncInterval: time.Hour}, store.New())
	byName := map[string]model.ScheduleInfo{}
	for _, s := range c.Schedules() {
		byName[s.Name] = s
	}
	if len(byName) != 4 || !byName["telemetry"].Enabled || byName["event-log"].Enabled || !byName["time-sync"].Enabled ||
		byName["auto-shutdown"].Enabled {
		t.Fatalf("schedules = %+v, want telemetry and time-sync enabled, event-log and auto-shutdown (interval 0) disabled", byName)
	}
	if !c.SetSchedule("telemetry", false) || c.routineEnabled(model.OpTelemetry) {
		t.Error("telemetry still enabled after disable")
	}
	if !c.SetSchedule("telemetry", true) || !c.routineEnabled(model.OpTelemetry) {
		t.Error("telemetry not re-enabled")
	}
	if c.SetSchedule("event-log", true) && c.routineEnabled(model.OpEventCapture) {
		t.Error("a routine with interval 0 must not run even when enabled")
	}
	if c.SetSchedule("nope", true) {
		t.Error("unknown schedule accepted")
	}
}
