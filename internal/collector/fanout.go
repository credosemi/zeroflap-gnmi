package collector

import (
	"context"
	"fmt"

	"github.com/credosemi/zf-gnmi/internal/model"
)

// fanOutSpec says how a job fans out over modules.
type fanOutSpec struct {
	job   int64
	op    model.OpKind             // shown as each interface's busy operation while its task runs
	links func(info cableInfo) int // links the body works on a module, planned on the job by the worker
	// bookkeeping marks a job that touches no hardware (set-mode): its tasks
	// run regardless of operation_mode and of what is in the cage.
	bookkeeping bool
	// disruptive marks a job whose tasks may take the link down or change how
	// the module runs: they run only on interfaces in debug mode.
	disruptive bool
	// gate, if set, is taken before each module's task is handed to its worker
	// and released when the task finishes or is dropped. It bounds how many
	// tasks of the job are on workers at once (firmware-concurrency) without
	// parking a worker: a module still waiting its turn keeps collecting.
	gate func(ctx context.Context) (release func(), err error)
}

// outcome is what a job gets back for one module: the task's result, or the
// reason the task never ran. dropped with unavailable false is the interface
// (its mode, a full backlog, shutdown); dropped with unavailable true is the
// module (absent, non-Credo, not ready, unreadable), with reason naming which.
// planned is how many links the worker planned on the job for the task; a
// dropped task planned nothing, and the job decides from the module's last
// known characterization (known) what the drop stands for.
type outcome[R any] struct {
	module      int
	iface       string
	result      R
	planned     int
	known       cableInfo // the module as the worker last knew it (zero if never)
	dropped     bool
	unavailable bool
	reason      string
}

// fanOut runs body once per module as a task on that module's worker and
// waits for every task to finish or be dropped. Results come back indexed like
// modules; each is written by exactly one worker before its task's done
// channel closes and read by the caller only after waitAll, so jobs sum their
// tallies from the slice with no shared counters.
//
// Tasks queue behind whatever is in flight on their interface and the job
// stays queued until the first runs (moduleWorker.exec moves it to running).
// operation_mode is the worker's business, not the job's: a task on a down
// interface comes back dropped with the mode as its reason (checked at
// dequeue, so it orders correctly against a set-mode submitted before it).
func fanOut[R any](ctx context.Context, c *Collector, spec fanOutSpec, modules []int, body func(ctx context.Context, w *moduleWorker, info cableInfo) R) []outcome[R] {
	if spec.disruptive {
		// Label the job from the flag that gates its tasks, before any task is
		// queued, so the job view never shows disruptive work as ordinary.
		c.jobsReg.Update(spec.job, func(j *model.Job) { j.Disruptive = true })
	}
	out := make([]outcome[R], len(modules))
	tasks := make([]*task, len(modules)) // nil where the gate refused the module
	for i, m := range modules {
		w := c.worker(m)
		out[i].module, out[i].iface = m, w.iface
		u := newTask(spec.job, spec.op, func(ctx context.Context, w *moduleWorker, info cableInfo) { out[i].result = body(ctx, w, info) })
		u.bookkeeping, u.disruptive, u.links = spec.bookkeeping, spec.disruptive, spec.links
		u.onDrop = func(reason string, unavailable bool) {
			out[i].dropped, out[i].unavailable, out[i].reason = true, unavailable, reason
		}
		out[i].known, _ = w.peek()
		if spec.gate != nil {
			release, err := spec.gate(ctx)
			if err != nil {
				out[i].dropped, out[i].reason = true, err.Error()
				continue
			}
			go func() { u.wait(); release() }()
		}
		tasks[i] = u
		w.submit(ctx, u)
	}
	for i, u := range tasks {
		if u != nil {
			u.wait()
			out[i].planned = u.planned
		}
	}
	return out
}

// userBlockedReason is the drop reason a worker gives a user task whose
// interface's mode rejects user jobs; jobs record such outcomes as blocked.
func userBlockedReason(mode model.OperationMode) string {
	return fmt.Sprintf("interface mode %s blocks user jobs", mode)
}

// disruptiveBlockedReason is the drop reason a worker gives a disruptive task
// on an interface not in debug; jobs record such outcomes as blocked.
func disruptiveBlockedReason(mode model.OperationMode) string {
	return fmt.Sprintf("interface mode %s blocks disruptive operations; set mode debug first", mode)
}

// dropCount is how many links a dropped task stands for: linksFor the module
// as the worker last knew it when that was a ready cable, else fallback.
func (r outcome[R]) dropCount(linksFor func(info cableInfo) int, fallback int) int {
	if linksFor != nil && r.known.ready() {
		return linksFor(r.known)
	}
	return fallback
}
