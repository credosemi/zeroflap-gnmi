// Package jobs tracks the collector's units of work for the job view: operator
// actions, and the jobs a managed collector starts on its own (onboarding).
// Periodic routines are not jobs. Active jobs are always retained; finished
// jobs share one bounded history.
package jobs

import (
	"maps"
	"sort"
	"sync"
	"time"

	"github.com/credosemi/zf-gnmi/internal/model"
)

// Registry stores active and recently-finished jobs. It is safe for concurrent
// use.
type Registry struct {
	mu        sync.Mutex
	seq       int64
	active    map[int64]*model.Job
	canceling map[int64]bool // active jobs an operator has asked to cancel
	finished  []*model.Job   // in finish order; trimmed to max
	max       int            // max finished jobs retained
	now       func() time.Time
}

// New returns a registry that keeps at most max finished jobs. A max below 1 is
// treated as 1.
func New(max int) *Registry {
	if max < 1 {
		max = 1
	}
	return &Registry{
		active:    make(map[int64]*model.Job),
		canceling: make(map[int64]bool),
		max:       max,
		now:       time.Now,
	}
}

// Start records a new operator job in the given non-terminal state and returns
// its id.
func (r *Registry) Start(kind model.OpKind, scope string, state model.OpState) int64 {
	return r.start(kind, scope, state, model.OriginOperator)
}

// StartAutomatic records a job the collector started on its own (onboarding),
// already running, and returns its id.
func (r *Registry) StartAutomatic(kind model.OpKind, scope string) int64 {
	return r.start(kind, scope, model.OpRunning, model.OriginAutomatic)
}

func (r *Registry) start(kind model.OpKind, scope string, state model.OpState, origin model.JobOrigin) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	id := r.seq
	now := r.now()
	r.active[id] = &model.Job{
		ID:      id,
		Kind:    kind,
		Scope:   scope,
		State:   state,
		Origin:  origin,
		Started: now,
		Updated: now,
	}
	return id
}

// Update mutates an active job in place (e.g. bumping counts, appending stdout,
// or changing state). It is a no-op if the job is unknown or already finished.
func (r *Registry) Update(id int64, fn func(*model.Job)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if j, ok := r.active[id]; ok {
		fn(j)
		j.Updated = r.now()
	}
}

// Result is the outcome of N links on one interface, recorded with Record.
type Result struct {
	Iface   string        // interface the links belong to; "" records job totals only
	Outcome model.Outcome // terminal result of the links
	N       int           // links covered; values below 1 count as 1
	Reason  string        // why a non-success happened; kept as LastReason
	Stdout  string        // optional line appended to the job log (newline added)
	// FromActive also moves the links out of Counts.Active, for jobs that
	// pre-count their runnable links as active.
	FromActive bool
}

// Record tallies res on an active job: the job's Counts, the interface's
// PerInterface entry and (optionally) its stdout, all under one lock so the
// aggregate and per-interface views never disagree. No-op for unknown or
// finished jobs.
func (r *Registry) Record(id int64, res Result) {
	n := max(res.N, 1)
	r.Update(id, func(j *model.Job) {
		addOutcome(&j.Counts, res.Outcome, n)
		if res.FromActive {
			j.Counts.Active -= n
		}
		if res.Iface != "" {
			ir := entry(j, res.Iface)
			switch res.Outcome {
			case model.OutcomeSucceeded:
				ir.Succeeded += n
			case model.OutcomeFailed:
				ir.Failed += n
			case model.OutcomeBlocked:
				ir.Blocked += n
			case model.OutcomeCanceled:
				ir.Canceled += n
			}
			if res.Outcome != model.OutcomeSucceeded && res.Reason != "" {
				ir.LastReason = res.Reason
			}
			j.PerInterface[res.Iface] = ir
		}
		if res.Stdout != "" {
			j.Stdout += res.Stdout + "\n"
		}
	})
}

// Plan adds n planned links for iface on an active job. The job's own
// Counts.Total is still set by the caller; Plan only feeds the per-interface
// view and CancelRemaining's per-interface attribution.
func (r *Registry) Plan(id int64, iface string, n int) {
	r.Update(id, func(j *model.Job) {
		ir := entry(j, iface)
		ir.Planned += n
		j.PerInterface[iface] = ir
	})
}

// CancelRemaining records every planned-but-unaccounted link as canceled, per
// interface (Planned minus its terminal tallies) and for the job as a whole
// (Total minus its terminal tallies), so counts reconcile when a routine stops
// early. It returns the job's resulting Canceled count.
func (r *Registry) CancelRemaining(id int64) (canceled int) {
	r.Update(id, func(j *model.Job) {
		for name, ir := range j.PerInterface {
			done := ir.Succeeded + ir.Failed + ir.Blocked + ir.Canceled
			if rem := ir.Planned - done; rem > 0 {
				ir.Canceled += rem
				j.PerInterface[name] = ir
			}
		}
		c := j.Counts
		if rem := c.Total - (c.Succeeded + c.Failed + c.Blocked + c.Canceled); rem > 0 {
			j.Counts.Canceled += rem
		}
		canceled = j.Counts.Canceled
	})
	return canceled
}

func entry(j *model.Job, iface string) model.InterfaceResult {
	if j.PerInterface == nil {
		j.PerInterface = make(map[string]model.InterfaceResult)
	}
	return j.PerInterface[iface]
}

func addOutcome(c *model.JobCounts, o model.Outcome, n int) {
	switch o {
	case model.OutcomeSucceeded:
		c.Succeeded += n
	case model.OutcomeFailed:
		c.Failed += n
	case model.OutcomeBlocked:
		c.Blocked += n
	case model.OutcomeCanceled:
		c.Canceled += n
	}
}

// Log appends one stdout line (a trailing newline is added) to an active job.
func (r *Registry) Log(id int64, line string) {
	r.Update(id, func(j *model.Job) { j.Stdout += line + "\n" })
}

// RequestCancel marks an active job for cancellation. A running job observes
// this at its next per-link boundary and stops before its remaining units. It
// returns false if the job is unknown or already finished.
func (r *Registry) RequestCancel(id int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.active[id]; !ok {
		return false
	}
	r.canceling[id] = true
	return true
}

// CancelRequested reports whether RequestCancel was called for a still-active
// job.
func (r *Registry) CancelRequested(id int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.canceling[id]
}

// Finish moves a job to the bounded finished history with a terminal state.
func (r *Registry) Finish(id int64, state model.OpState, detail string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	j, ok := r.active[id]
	if !ok {
		return
	}
	delete(r.active, id)
	delete(r.canceling, id)
	j.State = state
	j.Detail = detail
	j.Updated = r.now()
	if len(j.PerInterface) == 0 {
		j.PerInterface = nil
	}
	r.finished = append(r.finished, j)
	if n := len(r.finished) - r.max; n > 0 {
		r.finished = append(r.finished[:0:0], r.finished[n:]...)
	}
}

// Snapshot returns a copy of every known job (active and finished), most
// recently updated first.
func (r *Registry) Snapshot() []model.Job {
	r.mu.Lock()
	out := make([]model.Job, 0, len(r.active)+len(r.finished))
	// Copy PerInterface too: a shallow copy would share the map with Record
	// calls still mutating active jobs.
	for _, j := range r.active {
		cp := *j
		cp.PerInterface = maps.Clone(j.PerInterface)
		out = append(out, cp)
	}
	for _, j := range r.finished {
		cp := *j
		cp.PerInterface = maps.Clone(j.PerInterface)
		out = append(out, cp)
	}
	r.mu.Unlock()

	sort.Slice(out, func(i, j int) bool {
		if !out[i].Updated.Equal(out[j].Updated) {
			return out[i].Updated.After(out[j].Updated)
		}
		return out[i].ID > out[j].ID
	})
	return out
}
