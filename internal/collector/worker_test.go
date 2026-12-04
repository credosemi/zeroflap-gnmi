package collector

import (
	"context"
	"testing"
	"time"

	"github.com/credosemi/zf-gnmi/internal/config"
	"github.com/credosemi/zf-gnmi/internal/model"
	"github.com/credosemi/zf-gnmi/internal/store"
)

// workerCollector returns a collector with swp1 and swp2 in staging, so both
// allow background work.
func workerCollector() *Collector {
	c := New(&config.Config{ModuleRange: "0-1", Concurrency: 4, ProbeInterval: time.Hour, StateTTL: time.Hour}, store.New())
	f := newFakeTransport()
	f.setCable("CREDO", "CFZ8D8S2M12BA1HW")
	c.useTransport(f)
	c.setMode("swp1", model.ModeStaging)
	c.setMode("swp2", model.ModeStaging)
	return c
}

// holdTask submits a task on module m that runs until the returned release is
// called, standing in for an operator job occupying that interface. started is
// closed once the task is running.
func holdTask(t *testing.T, c *Collector, m int, job int64) (started <-chan struct{}, release func()) {
	t.Helper()
	run := make(chan struct{})
	done := make(chan struct{})
	u := newTask(job, model.OpClearCounters, func(ctx context.Context, w *moduleWorker, _ cableInfo) {
		close(run)
		select {
		case <-done:
		case <-ctx.Done():
		}
	})
	if !c.worker(m).submit(context.Background(), u) {
		t.Fatal("submit refused")
	}
	return run, func() { close(done) }
}

// taskProbe submits a task on module m and returns a channel that receives
// true once it has run, or false if it was dropped.
func taskProbe(c *Collector, m int) <-chan bool {
	out := make(chan bool, 1)
	u := newTask(0, model.OpClearCounters, func(context.Context, *moduleWorker, cableInfo) { out <- true })
	u.onDrop = func(string, bool) { out <- false }
	c.worker(m).submit(context.Background(), u)
	return out
}

func expect(t *testing.T, ch <-chan bool, want bool, msg string) {
	t.Helper()
	select {
	case got := <-ch:
		if got != want {
			t.Fatalf("%s: got %v, want %v", msg, got, want)
		}
	case <-time.After(time.Second):
		t.Fatalf("%s: timed out", msg)
	}
}

func expectPending(t *testing.T, ch <-chan bool, msg string) {
	t.Helper()
	select {
	case got := <-ch:
		t.Fatalf("%s: unit finished (%v), want still pending", msg, got)
	case <-time.After(50 * time.Millisecond):
	}
}

// TestWorkerTaskExcludesOnlyItsInterface verifies a task on swp1 holds off
// further work on swp1 but not on swp2.
func TestWorkerTaskExcludesOnlyItsInterface(t *testing.T) {
	c := workerCollector()
	started, release := holdTask(t, c, 0, 0)
	<-started

	expect(t, taskProbe(c, 1), true, "task on swp2 while swp1 is held")

	swp1 := taskProbe(c, 0)
	expectPending(t, swp1, "task on swp1 while another holds it")

	release()
	expect(t, swp1, true, "task on swp1 after the holder released")
}

// TestWorkerTaskRunsBeforeDueRoutine verifies an operator task goes ahead of a
// periodic routine that is due: with telemetry due on a collecting interface, a
// task submitted while another task holds the module runs before the routine.
func TestWorkerTaskRunsBeforeDueRoutine(t *testing.T) {
	c := New(&config.Config{ModuleRange: "0-0", Concurrency: 4, ProbeInterval: time.Hour, StateTTL: time.Hour,
		PollInterval: 50 * time.Millisecond, Sides: []string{"Host"}, Targets: []string{"Local"}, Attempts: 1}, store.New())
	f := newFakeTransport()
	f.setCable("CREDO", "CFZ8D8S2M12BA1HW")
	c.useTransport(f)
	c.setMode("swp1", model.ModeStaging)
	w := c.worker(0)
	waitCharacterized(t, w)
	// Let the first periodic routine land so the baseline below is quiet.
	waitFor(t, func() bool { ls, _ := c.state.Get("swp1"); return !ls.Telemetry.At.IsZero() })

	started, release := holdTask(t, c, 0, 0)
	<-started
	// Telemetry comes due while the holder runs (the routine interval is short and
	// the holder outlasts it), so when the holder releases the worker has both a
	// queued task and a due routine; the task must go first.
	time.Sleep(60 * time.Millisecond)
	// The task records the CDB write count as it runs: if the due routine had
	// gone first, writes would have moved.
	ran := make(chan int, 1)
	u := newTask(0, model.OpClearCounters, func(context.Context, *moduleWorker, cableInfo) {
		f.mu.Lock()
		defer f.mu.Unlock()
		ran <- f.writes
	})
	w.submit(context.Background(), u)
	f.mu.Lock()
	writesBefore := f.writes
	f.mu.Unlock()

	release()
	var writesAtTask int
	select {
	case writesAtTask = <-ran:
	case <-time.After(time.Second):
		t.Fatal("queued task did not run after the holder released")
	}
	if writesAtTask != writesBefore {
		t.Errorf("telemetry routine ran before the queued task (%d CDB writes)", writesAtTask-writesBefore)
	}
	// With the queue empty the due routine runs.
	waitFor(t, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.writes > writesAtTask
	})
}

// TestWorkerProvisioningAcceptsTasks verifies a provisioning interface still
// accepts operator tasks (it only withholds periodic collection).
func TestWorkerProvisioningAcceptsTasks(t *testing.T) {
	c := workerCollector()
	c.setMode("swp1", model.ModeProvisioning)
	waitCharacterized(t, c.worker(0))
	expect(t, taskProbe(c, 0), true, "task on a provisioning interface")
}

// TestWorkerDisruptiveNeedsDebug verifies a disruptive task is dropped as
// blocked on an interface in any mode but debug, and runs once it is in debug.
func TestWorkerDisruptiveNeedsDebug(t *testing.T) {
	c := workerCollector()
	waitCharacterized(t, c.worker(0))
	probe := func() (<-chan bool, *string) {
		out, reason := make(chan bool, 1), new(string)
		u := newTask(0, model.OpCMISAccess, func(context.Context, *moduleWorker, cableInfo) { out <- true })
		u.disruptive = true
		u.onDrop = func(r string, unavailable bool) {
			*reason = r
			out <- unavailable
		}
		c.worker(0).submit(context.Background(), u)
		return out, reason
	}
	for _, mode := range []model.OperationMode{model.ModeProvisioning, model.ModeStaging, model.ModeProduction} {
		c.setMode("swp1", mode)
		out, reason := probe()
		expect(t, out, false, "disruptive task in "+string(mode)) // dropped, not unavailable
		if want := disruptiveBlockedReason(mode); *reason != want {
			t.Errorf("%s: drop reason = %q, want %q", mode, *reason, want)
		}
	}
	expect(t, taskProbe(c, 0), true, "ordinary task in production")

	c.setMode("swp1", model.ModeDebug)
	out, _ := probe()
	expect(t, out, true, "disruptive task in debug")
}

// TestWorkerModeRecheckedAtDequeue verifies a mode change made while a task is
// queued is honoured when the worker reaches it: down drops the task.
func TestWorkerModeRecheckedAtDequeue(t *testing.T) {
	c := workerCollector()
	started, release := holdTask(t, c, 0, 0)
	<-started

	queued := taskProbe(c, 0)
	expectPending(t, queued, "task queued behind another")
	c.setMode("swp1", model.ModeDown)
	release()
	expect(t, queued, false, "task dequeued after the interface went down")
}

// jobState returns job id's current state from the registry snapshot.
func jobState(c *Collector, id int64) model.OpState {
	for _, j := range c.jobsReg.Snapshot() {
		if j.ID == id {
			return j.State
		}
	}
	return ""
}

// TestUserJobQueuedUntilUnitRuns verifies a user job whose task is queued
// behind other work stays queued, and turns running once its task starts on
// the worker.
func TestUserJobQueuedUntilUnitRuns(t *testing.T) {
	c := workerCollector()
	holderStarted, holderRelease := holdTask(t, c, 0, 0)
	<-holderStarted

	id := c.jobsReg.Start(model.OpClearCounters, "swp1", model.OpQueued)
	started, release := holdTask(t, c, 0, id)
	if got := jobState(c, id); got != model.OpQueued {
		t.Fatalf("job state = %q, want queued while another task holds swp1", got)
	}

	holderRelease()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("job's task did not run after the holder released swp1")
	}
	if got := jobState(c, id); got != model.OpRunning {
		t.Errorf("job state = %q once the task runs, want running", got)
	}
	release()
}

// TestWorkerStopDropsQueued verifies a stopping worker drops queued tasks,
// calling onDrop and closing done, so no job waits forever.
func TestWorkerStopDropsQueued(t *testing.T) {
	c := New(&config.Config{ModuleRange: "0-1", Concurrency: 4, ProbeInterval: time.Hour, StateTTL: time.Hour}, store.New())
	f := newFakeTransport()
	f.setCable("CREDO", "CFZ8D8S2M12BA1HW")
	c.useTransport(f)
	ctx, cancel := context.WithCancel(context.Background())
	c.baseCtx = ctx // before any worker starts, so they run under ctx
	c.setMode("swp1", model.ModeStaging)
	started, release := holdTask(t, c, 0, 0)
	<-started
	queued := taskProbe(c, 0)
	expectPending(t, queued, "task queued behind another")

	cancel()
	release()
	expect(t, queued, false, "queued task dropped on stop")
	select {
	case <-c.worker(0).stopped:
	case <-time.After(time.Second):
		t.Fatal("worker did not stop")
	}
	stopped := newTask(0, model.OpClearCounters, func(context.Context, *moduleWorker, cableInfo) {})
	if c.worker(0).submit(context.Background(), stopped) {
		t.Error("submit accepted after the worker stopped")
	}
}

// TestWorkerCheckNeverOverlapsTask verifies the worker's module check never
// runs while a task holds the module: an identity expired mid-task is re-read
// only once the task has finished.
func TestWorkerCheckNeverOverlapsTask(t *testing.T) {
	c := workerCollector()
	f := newFakeTransport()
	f.setCable("CREDO", "CFZ8D8S2M12BA1HW")
	c.useTransport(f)
	w := c.worker(0)
	waitCharacterized(t, w)
	// A task behind the characterization: when it runs, the loop's check
	// (identity and any static capture) has finished.
	settle := newTask(0, model.OpClearCounters, func(context.Context, *moduleWorker, cableInfo) {})
	w.submit(context.Background(), settle)
	settle.wait()
	f.mu.Lock()
	base := f.reads
	f.mu.Unlock()

	started, release := holdTask(t, c, 0, 0)
	<-started
	w.taskFailed(&transportError{"timeout"}) // expires identity (worker goroutine is in the held task)
	time.Sleep(50 * time.Millisecond)
	f.mu.Lock()
	during := f.reads - base
	f.mu.Unlock()
	if during != 0 {
		t.Fatalf("check issued %d reads while a task held the module, want 0", during)
	}

	release()
	deadline := time.Now().Add(time.Second)
	for {
		f.mu.Lock()
		n := f.reads - base
		f.mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("recheck did not run after the holding task finished")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// waitCharacterized blocks until the worker has characterized a ready module.
func waitCharacterized(t *testing.T, w *moduleWorker) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if info, ok := w.peek(); ok && info.ready() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: worker did not characterize its module", w.iface)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestTaskTransportFailureExpiresIdentity verifies a transport-level failure
// reported by a task makes the worker re-read identity before its next task,
// while a CDB-level failure (the module answered) does not.
func TestTaskTransportFailureExpiresIdentity(t *testing.T) {
	c := New(&config.Config{ModuleRange: "0-0", Concurrency: 4, ProbeInterval: time.Hour, StateTTL: time.Hour}, store.New())
	f := newFakeTransport()
	f.setCable("CREDO", "CFZ8D8S2M12BA1HW")
	c.useTransport(f)
	c.setMode("swp1", model.ModeStaging)
	w := c.worker(0)
	waitCharacterized(t, w)

	readsAfter := func(report error) int {
		t.Helper()
		f.mu.Lock()
		base := f.reads
		f.mu.Unlock()
		u := newTask(0, model.OpClearCounters, func(_ context.Context, w *moduleWorker, _ cableInfo) { w.taskFailed(report) })
		w.submit(context.Background(), u)
		u.wait()
		// A follow-up task forces the loop through check() first.
		u2 := newTask(0, model.OpClearCounters, func(context.Context, *moduleWorker, cableInfo) {})
		w.submit(context.Background(), u2)
		u2.wait()
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.reads - base
	}
	if n := readsAfter(&cdbError{"CDB status 0x40"}); n != 0 {
		t.Errorf("CDB error caused %d identity reads, want 0 (module answered)", n)
	}
	if n := readsAfter(&transportError{"timeout"}); n != 1 {
		t.Errorf("transport failure caused %d reads, want 1 (identity only; same cable keeps its state and static data)", n)
	}
	if info, ok := w.peek(); !ok || !info.ready() {
		t.Errorf("same cable after re-read: %+v %v, want still ready with state kept", info, ok)
	}
}
