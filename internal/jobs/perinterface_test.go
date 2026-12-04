package jobs

import (
	"fmt"
	"sync"
	"testing"

	"github.com/credosemi/zf-gnmi/internal/model"
)

// jobByID returns the snapshot of one job.
func jobByID(t *testing.T, r *Registry, id int64) model.Job {
	t.Helper()
	for _, j := range r.Snapshot() {
		if j.ID == id {
			return j
		}
	}
	t.Fatalf("job %d not in snapshot", id)
	return model.Job{}
}

func TestRecordUpdatesCountsInterfaceAndStdout(t *testing.T) {
	r := New(10)
	id := r.Start(model.OpClearCounters, "all", model.OpRunning)
	r.Plan(id, "swp1", 4)
	r.Plan(id, "swp2", 2)

	r.Record(id, Result{Iface: "swp1", Outcome: model.OutcomeSucceeded, Stdout: "swp1 ok"})
	r.Record(id, Result{Iface: "swp1", Outcome: model.OutcomeFailed, Reason: "first error"})
	r.Record(id, Result{Iface: "swp1", Outcome: model.OutcomeFailed, N: 2, Reason: "second error"})
	r.Record(id, Result{Iface: "swp2", Outcome: model.OutcomeBlocked, N: 2, Reason: "mode down"})
	r.Record(id, Result{Iface: "swp2", Outcome: model.OutcomeSucceeded, Reason: "ignored for success"})

	j := jobByID(t, r, id)
	if j.Counts.Succeeded != 2 || j.Counts.Failed != 3 || j.Counts.Blocked != 2 {
		t.Errorf("job counts = %+v, want ok 2, failed 3, blocked 2", j.Counts)
	}
	want1 := model.InterfaceResult{Planned: 4, Succeeded: 1, Failed: 3, LastReason: "second error"}
	if got := j.PerInterface["swp1"]; got != want1 {
		t.Errorf("swp1 = %+v, want %+v", got, want1)
	}
	want2 := model.InterfaceResult{Planned: 2, Succeeded: 1, Blocked: 2, LastReason: "mode down"}
	if got := j.PerInterface["swp2"]; got != want2 {
		t.Errorf("swp2 = %+v, want %+v (success must not overwrite LastReason)", got, want2)
	}
	if j.Stdout != "swp1 ok\n" {
		t.Errorf("stdout = %q, want one line", j.Stdout)
	}
}

func TestRecordFromActive(t *testing.T) {
	r := New(10)
	id := r.Start(model.OpClearEventLogs, "all", model.OpRunning)
	r.Update(id, func(j *model.Job) { j.Counts.Active = 3 })

	r.Record(id, Result{Iface: "swp1", Outcome: model.OutcomeSucceeded, FromActive: true})
	r.Record(id, Result{Iface: "swp1", Outcome: model.OutcomeCanceled, FromActive: true, N: 2})

	if j := jobByID(t, r, id); j.Counts.Active != 0 || j.Counts.Canceled != 2 {
		t.Errorf("counts = %+v, want active 0, canceled 2", j.Counts)
	}
}

func TestRecordWithoutInterfaceTouchesOnlyTotals(t *testing.T) {
	r := New(10)
	id := r.Start(model.OpSetMode, "all", model.OpRunning)
	r.Record(id, Result{Outcome: model.OutcomeFailed, Reason: "no iface"})
	j := jobByID(t, r, id)
	if j.Counts.Failed != 1 || j.PerInterface != nil {
		t.Errorf("counts = %+v, PerInterface = %v; want failed 1 and no per-interface entry", j.Counts, j.PerInterface)
	}
}

func TestCancelRemainingAttributesPerInterface(t *testing.T) {
	r := New(10)
	id := r.Start(model.OpTelemetry, "all", model.OpRunning)
	r.Update(id, func(j *model.Job) { j.Counts.Total = 10 })
	r.Plan(id, "swp1", 8)
	r.Plan(id, "swp2", 2)
	r.Record(id, Result{Iface: "swp1", Outcome: model.OutcomeSucceeded, N: 5})
	r.Record(id, Result{Iface: "swp2", Outcome: model.OutcomeSucceeded, N: 2})

	if got := r.CancelRemaining(id); got != 3 {
		t.Fatalf("CancelRemaining = %d, want 3", got)
	}
	j := jobByID(t, r, id)
	if ir := j.PerInterface["swp1"]; ir.Canceled != 3 {
		t.Errorf("swp1 canceled = %d, want 3", ir.Canceled)
	}
	if ir := j.PerInterface["swp2"]; ir.Canceled != 0 {
		t.Errorf("swp2 canceled = %d, want 0 (fully accounted)", ir.Canceled)
	}
	c := j.Counts
	if c.Succeeded+c.Failed+c.Blocked+c.Canceled != c.Total {
		t.Errorf("job counts %+v do not reconcile with Total", c)
	}
}

func TestSnapshotDeepCopiesPerInterface(t *testing.T) {
	r := New(10)
	id := r.Start(model.OpClearCounters, "all", model.OpRunning)
	r.Record(id, Result{Iface: "swp1", Outcome: model.OutcomeSucceeded})

	before := jobByID(t, r, id)
	r.Record(id, Result{Iface: "swp1", Outcome: model.OutcomeFailed, Reason: "later"})
	r.Record(id, Result{Iface: "swp2", Outcome: model.OutcomeSucceeded})

	if ir := before.PerInterface["swp1"]; ir.Failed != 0 || ir.LastReason != "" {
		t.Errorf("earlier snapshot changed after Record: %+v", ir)
	}
	if _, ok := before.PerInterface["swp2"]; ok {
		t.Error("earlier snapshot gained an interface recorded after it was taken")
	}
}

// TestRecordSnapshotConcurrent exercises Record and Snapshot together; run with
// -race to catch any sharing of the PerInterface map.
func TestRecordSnapshotConcurrent(t *testing.T) {
	r := New(10)
	id := r.Start(model.OpTelemetry, "all", model.OpRunning)
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				r.Record(id, Result{Iface: fmt.Sprintf("swp%d", w), Outcome: model.OutcomeSucceeded})
			}
		}(w)
	}
	seen := 0
	for i := 0; i < 200; i++ {
		for _, j := range r.Snapshot() {
			for _, ir := range j.PerInterface {
				seen += ir.Succeeded // read every entry while writers run
			}
		}
	}
	_ = seen
	wg.Wait()
	if j := jobByID(t, r, id); j.Counts.Succeeded != 800 {
		t.Errorf("succeeded = %d, want 800", j.Counts.Succeeded)
	}
}
