package jobs

import (
	"testing"

	"github.com/credosemi/zf-gnmi/internal/model"
)

func TestStartUpdateFinish(t *testing.T) {
	r := New(10)
	id := r.Start(model.OpClearEventLogs, "swp1 dport0", model.OpQueued)

	snap := r.Snapshot()
	if len(snap) != 1 || snap[0].State != model.OpQueued {
		t.Fatalf("after Start snapshot = %+v", snap)
	}

	r.Update(id, func(j *model.Job) { j.State = model.OpRunning })
	if snap = r.Snapshot(); snap[0].State != model.OpRunning {
		t.Fatalf("after Update state = %q, want running", snap[0].State)
	}

	r.Finish(id, model.OpCompleted, "done")
	if snap = r.Snapshot(); snap[0].State != model.OpCompleted || snap[0].Detail != "done" {
		t.Fatalf("after Finish = %+v, want completed with detail", snap[0])
	}
}

func TestRequestCancel(t *testing.T) {
	r := New(10)
	id := r.Start(model.OpClearEventLogs, "swp1", model.OpRunning)
	if r.CancelRequested(id) {
		t.Fatal("CancelRequested = true before any request")
	}
	if !r.RequestCancel(id) {
		t.Fatal("RequestCancel = false for an active job")
	}
	if !r.CancelRequested(id) {
		t.Fatal("CancelRequested = false after RequestCancel")
	}

	// A finished job clears its cancel flag and rejects further requests.
	r.Finish(id, model.OpCanceled, "canceled by operator")
	if r.CancelRequested(id) {
		t.Error("CancelRequested = true after Finish")
	}
	if r.RequestCancel(id) {
		t.Error("RequestCancel = true for a finished job")
	}
	if r.RequestCancel(999) {
		t.Error("RequestCancel = true for an unknown job")
	}
}

func TestLogAndCounts(t *testing.T) {
	r := New(10)
	id := r.Start(model.OpClearEventLogs, "swp1", model.OpRunning)
	r.Update(id, func(j *model.Job) { j.Counts.Active = 2 })
	r.Log(id, "swp1 dport0 local: completed")
	r.Update(id, func(j *model.Job) {
		j.Counts.Active--
		j.Counts.Succeeded++
	})
	r.Finish(id, model.OpCompleted, "")

	snap := r.Snapshot()
	if snap[0].Counts.Succeeded != 1 || snap[0].Counts.Active != 1 {
		t.Errorf("counts = %+v, want succeeded 1 active 1", snap[0].Counts)
	}
	if snap[0].Stdout != "swp1 dport0 local: completed\n" {
		t.Errorf("stdout = %q, want the appended line", snap[0].Stdout)
	}
}

func TestHistoryBounded(t *testing.T) {
	r := New(3)
	// 6 jobs finished; only the last 3 are retained.
	for i := 0; i < 6; i++ {
		id := r.Start(model.OpClearEventLogs, "swp1", model.OpRunning)
		r.Finish(id, model.OpCompleted, "")
	}
	if n := len(r.Snapshot()); n != 3 {
		t.Errorf("retained jobs = %d, want 3 (bounded)", n)
	}
}

func TestActiveAlwaysKept(t *testing.T) {
	r := New(1)
	// Two active background jobs plus one finished; active are never trimmed.
	a := r.Start(model.OpTelemetry, "all", model.OpRunning)
	_ = r.Start(model.OpEventCapture, "all", model.OpRunning)
	fin := r.Start(model.OpTelemetry, "all", model.OpRunning)
	r.Finish(fin, model.OpCompleted, "")
	_ = a

	active := 0
	for _, j := range r.Snapshot() {
		if j.State == model.OpRunning {
			active++
		}
	}
	if active != 2 {
		t.Errorf("active jobs = %d, want 2", active)
	}
}

// TestStartOrigin: Start records an operator job, StartAutomatic a running
// automatic one (managed-mode onboarding).
func TestStartOrigin(t *testing.T) {
	r := New(10)
	op := r.Start(model.OpClearCounters, "all", model.OpQueued)
	auto := r.StartAutomatic(model.OpOnboard, "swp1")
	for _, j := range r.Snapshot() {
		switch j.ID {
		case op:
			if j.Origin != model.OriginOperator || j.State != model.OpQueued {
				t.Errorf("Start job = origin %q state %q, want operator queued", j.Origin, j.State)
			}
		case auto:
			if j.Origin != model.OriginAutomatic || j.State != model.OpRunning || j.Kind != model.OpOnboard {
				t.Errorf("StartAutomatic job = %+v, want automatic running onboard", j)
			}
		}
	}
}
