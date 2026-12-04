package collector

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/credosemi/zf-gnmi/internal/config"
	"github.com/credosemi/zf-gnmi/internal/model"
	"github.com/credosemi/zf-gnmi/internal/persist"
	"github.com/credosemi/zf-gnmi/internal/store"
)

func openPersist(t *testing.T, dir string) *persist.Store {
	t.Helper()
	ps, err := persist.Open(dir, nil)
	if err != nil {
		t.Fatalf("persist.Open: %v", err)
	}
	t.Cleanup(ps.Close)
	return ps
}

func stateStoreCfg(bin string) *config.Config {
	return &config.Config{
		Sides:              []string{"Media", "Host"},
		Targets:            []string{"Local", "Remote"},
		ModuleRange:        "0",
		Concurrency:        1,
		Attempts:           3,
		OpTimeout:          15 * time.Second,
		PollInterval:       time.Second,
		EventLogCount:      3,
		EventLogMaxBatches: 10,
		EventLogInterval:   time.Minute,
		ProbeInterval:      time.Minute,
		MstDev:             "sim0",
		MlxregBin:          bin,
		StateTTL:           time.Hour,
		JobHistory:         16,
	}
}

// waitJobDone returns the first job of kind once it has completed.
func waitJobDone(t *testing.T, c *Collector, kind model.OpKind) model.Job {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, j := range c.jobsReg.Snapshot() {
			if j.Kind == kind && j.State == model.OpCompleted {
				return j
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no completed %s job", kind)
	return model.Job{}
}

// TestEventLogCursorsSurviveRestart restores persisted positions into the
// owning worker and drops them when the characterized module has changed.
func TestEventLogCursorsSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	k := elogKey{iface: "swp1", target: "Remote", module: 0}
	pk := persistKey(k)
	ps := openPersist(t, dir)
	if err := ps.SaveCursors(map[persist.CursorKey]persist.Cursor{
		pk: {UID: 9, Serial: "A", RemoteSerial: "R"},
	}); err != nil {
		t.Fatal(err)
	}
	ps.Close()

	ps = openPersist(t, dir)
	c := New(stateStoreCfg(""), store.New())
	c.SetPersist(ps)
	c.restoreState()
	w := newModuleWorker(c, 0)
	c.restoreEventCursor(w, k, "A", "R")
	if got := w.eventCursor(k); got != 9 {
		t.Fatalf("restored cursor = %d, want 9", got)
	}
	w.setEventCursor(k, 12, "A", "R")
	c.restoreEventCursor(w, k, "A", "R")
	if got := w.eventCursor(k); got != 12 {
		t.Errorf("repeated restore rewound cursor to %d, want 12", got)
	}
	c.restoreEventCursor(w, k, "A", "S")
	if got := w.eventCursor(k); got != -1 {
		t.Errorf("cursor after far-end swap = %d, want -1", got)
	}
	ps.Close()

	ps = openPersist(t, dir)
	c = New(stateStoreCfg(""), store.New())
	c.SetPersist(ps)
	c.restoreState()
	w = newModuleWorker(c, 0)
	c.restoreEventCursor(w, k, "B", "R")
	if got := w.eventCursor(k); got != -1 {
		t.Errorf("cursor after module swap = %d, want -1", got)
	}
	if _, ok := ps.Cursors()[pk]; ok {
		t.Error("stale cursor remains persisted after module swap")
	}
}

func TestRestoreEventCursorSerialValidation(t *testing.T) {
	k := elogKey{iface: "swp1", target: "Remote", module: 0}
	cases := []struct {
		name           string
		stored         elogCursor
		serial, remote string
		keep           bool
	}{
		{"same module", elogCursor{uid: 9, serial: "A", remoteSerial: "R"}, "A", "R", true},
		{"local swapped", elogCursor{uid: 9, serial: "A", remoteSerial: "R"}, "B", "R", false},
		{"far end swapped", elogCursor{uid: 9, serial: "A", remoteSerial: "R"}, "A", "S", false},
		{"far end unknown now", elogCursor{uid: 9, serial: "A", remoteSerial: "R"}, "A", "", true},
		{"far end never recorded", elogCursor{uid: 9, serial: "A"}, "A", "S", true},
		{"no recorded serial", elogCursor{uid: 9}, "A", "S", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := New(stateStoreCfg(""), store.New())
			c.persistCursors[k] = tc.stored
			w := newModuleWorker(c, 0)
			c.restoreEventCursor(w, k, tc.serial, tc.remote)
			kept := w.eventCursor(k) >= 0
			if kept != tc.keep {
				t.Errorf("kept = %v, want %v", kept, tc.keep)
			}
		})
	}
}

func TestWorkerCursorKeepsKnownRemoteSerial(t *testing.T) {
	c := New(stateStoreCfg(""), store.New())
	k := elogKey{iface: "swp1", target: "Remote", module: 0}
	w := newModuleWorker(c, 0)
	w.setEventCursor(k, 5, "A", "R")
	w.setEventCursor(k, 7, "A", "") // link down: far end unknown this pass
	if got := c.persistCursors[k]; got != (elogCursor{uid: 7, serial: "A", remoteSerial: "R"}) {
		t.Errorf("cursor = %+v", got)
	}
	w.setEventCursor(k, -1, "A", "")
	if got := w.eventCursor(k); got != 7 {
		t.Errorf("a negative uid overwrote the cursor: %d", got)
	}
}

// A reset (event-log clear) deletes the persisted cursor too, so a restart does
// not resume past the wiped log.
func TestResetEventCursorDeletesPersisted(t *testing.T) {
	ps := openPersist(t, t.TempDir())
	c := New(stateStoreCfg(""), store.New())
	c.SetPersist(ps)
	k := elogKey{iface: "swp1", target: "Local", module: 0}
	w := newModuleWorker(c, 0)
	w.setEventCursor(k, 5, "A", "")
	c.flushEventCursors()
	if len(ps.Cursors()) != 1 {
		t.Fatalf("cursor not persisted: %v", ps.Cursors())
	}
	w.resetEventCursor(k)
	if len(ps.Cursors()) != 0 {
		t.Errorf("persisted cursor survived a reset: %v", ps.Cursors())
	}
}

func TestModesPersistAndRestore(t *testing.T) {
	dir := t.TempDir()
	ps := openPersist(t, dir)
	c := New(stateStoreCfg(""), store.New())
	c.SetPersist(ps)
	ctx, cancel := context.WithCancel(context.Background())
	c.baseCtx = ctx
	defer cancel()

	c.SetModes([]string{"swp1", "swp2"}, model.ModeStaging)
	if j := waitJobDone(t, c, model.OpSetMode); strings.Contains(j.Detail, "not persisted") {
		t.Errorf("unexpected persistence warning: %q", j.Detail)
	}
	if m := ps.Modes(); m["swp1"] != model.ModeStaging || m["swp2"] != model.ModeStaging {
		t.Fatalf("persisted modes = %v", m)
	}

	c2 := New(stateStoreCfg(""), store.New())
	c2.SetPersist(ps)
	c2.restoreState()
	if got := c2.state.Mode("swp1"); got != model.ModeStaging {
		t.Errorf("restored swp1 mode = %s, want staging", got)
	}
	if got := c2.state.Mode("swp3"); got != model.ModeDefault {
		t.Errorf("untouched swp3 mode = %s, want the default", got)
	}
}

// A failed write leaves the mode applied and says so in the job detail.
func TestModeAppliedWhenPersistFails(t *testing.T) {
	ps := openPersist(t, t.TempDir())
	ps.Close() // every write now fails
	c := New(stateStoreCfg(""), store.New())
	c.SetPersist(ps)
	ctx, cancel := context.WithCancel(context.Background())
	c.baseCtx = ctx
	defer cancel()

	c.SetModes([]string{"swp1"}, model.ModeStaging)
	j := waitJobDone(t, c, model.OpSetMode)
	if got := c.state.Mode("swp1"); got != model.ModeStaging {
		t.Errorf("mode = %s, want staging despite the failed write", got)
	}
	if !strings.Contains(j.Detail, "applied but not persisted") {
		t.Errorf("job detail = %q, want a persistence warning", j.Detail)
	}
}
