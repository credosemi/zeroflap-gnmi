package collector

import (
	"context"
	"fmt"
	"strings"

	"github.com/credosemi/zf-gnmi/internal/jobs"
	"github.com/credosemi/zf-gnmi/internal/model"
)

// StartOp begins an operation over the interfaces matching scope as a user
// job: one task per module on its worker, each checked before its links are
// planned, marking the interface busy while its CDB transactions run and back
// to idle when they finish. An interface whose operation_mode rejects user jobs
// has its task dropped by its worker and is recorded as blocked in the job log
// (it stays idle). Scope is resolved synchronously so a scope that matches
// nothing fails fast. It returns the job id and the number of links planned
// from what the workers currently know of their modules; the job's Total is
// authoritative.
func (c *Collector) StartOp(ctx context.Context, op model.OpKind, scope model.OpScope) (int64, int, error) {
	switch op {
	case model.OpClearEventLogs:
		// Record the job first so it appears in the queue immediately.
		id := c.jobsReg.Start(op, opScopeSummary(scope), model.OpQueued)
		linksFor := func(info cableInfo) int { return len(c.moduleLinksMatching(info, scope.EventScope())) }
		modules := c.matchingModules(scope.MatchesInterface)
		if len(modules) == 0 {
			c.jobsReg.Finish(id, model.OpFailed, "no interfaces match the requested scope")
			return id, 0, fmt.Errorf("no interfaces match the requested scope")
		}
		planned := 0
		for _, m := range modules {
			if info, ok := c.worker(m).peek(); ok && info.ready() {
				planned += linksFor(info)
			}
		}
		// The op outlives the Set RPC, so detach from its (soon-cancelled) ctx.
		runCtx := context.WithoutCancel(ctx)
		go func() {
			completed, failed, blocked := c.runClearEventLogs(runCtx, id, scope, modules)
			switch {
			case c.jobsReg.CancelRequested(id):
				var canceled int
				c.jobsReg.Update(id, func(j *model.Job) { canceled = j.Counts.Canceled })
				c.jobsReg.Finish(id, model.OpCanceled,
					fmt.Sprintf("canceled by operator (%d links canceled)", canceled))
			case failed > 0:
				c.jobsReg.Finish(id, model.OpFailed, fmt.Sprintf("%d links failed", failed))
			case completed == 0 && blocked > 0:
				c.jobsReg.Finish(id, model.OpBlocked, "all matched interfaces block user jobs")
			case completed == 0:
				c.jobsReg.Finish(id, model.OpFailed, "no links match the requested scope")
			default:
				c.jobsReg.Finish(id, model.OpCompleted, "")
			}
		}()
		return id, planned, nil
	default:
		return 0, 0, fmt.Errorf("unsupported operation %q", op)
	}
}

// opScopeSummary renders an OpScope as a short human-readable job scope label.
func opScopeSummary(s model.OpScope) string {
	var parts []string
	if label := ifaceLabel(s.Interface, s.Interfaces); label != "" {
		parts = append(parts, label)
	}
	if s.Target != "" {
		parts = append(parts, s.Target)
	}
	if s.Module != nil {
		parts = append(parts, fmt.Sprintf("module%d", *s.Module))
	}
	if s.Dport != nil {
		parts = append(parts, fmt.Sprintf("dport%d", *s.Dport))
	}
	if s.Side != "" {
		parts = append(parts, s.Side)
	}
	if len(parts) == 0 {
		return "all"
	}
	return strings.Join(parts, " ")
}

// eventScopeSummary renders an EventScope as a short human-readable job scope
// label. Event logs have no dport or side dimension.
func eventScopeSummary(s model.EventScope) string {
	var parts []string
	if label := ifaceLabel(s.Interface, s.Interfaces); label != "" {
		parts = append(parts, label)
	}
	if s.Target != "" {
		parts = append(parts, s.Target)
	}
	if s.Module != nil {
		parts = append(parts, fmt.Sprintf("module%d", *s.Module))
	}
	if len(parts) == 0 {
		return "all"
	}
	return strings.Join(parts, " ")
}

// clearScopeSummary renders a ClearScope as a short human-readable job scope
// label, matching the opScopeSummary layout (interface, target, module, dport,
// side).
func clearScopeSummary(s model.ClearScope) string {
	var parts []string
	if label := ifaceLabel(s.Interface, s.Interfaces); label != "" {
		parts = append(parts, label)
	}
	if s.Target != "" {
		parts = append(parts, s.Target)
	}
	if s.Module != nil {
		parts = append(parts, fmt.Sprintf("module%d", *s.Module))
	}
	if s.Dport != nil {
		parts = append(parts, fmt.Sprintf("dport%d", *s.Dport))
	}
	if s.Side != "" {
		parts = append(parts, s.Side)
	}
	if len(parts) == 0 {
		return "all"
	}
	return strings.Join(parts, " ")
}

// ifaceLabel renders an interface selection (single name and/or list) for a job
// scope summary or log line; it returns "" when nothing is selected (all).
func ifaceLabel(single string, list []string) string {
	if len(list) > 0 {
		return strings.Join(list, ",")
	}
	return single
}

// LinkStates returns the current state of every link matching scope.
func (c *Collector) LinkStates(scope model.OpScope) []model.LinkState {
	return c.state.Snapshot(scope)
}

// runClearEventLogs executes a clear-eventlogs operation over modules. Each
// module runs one user task on its worker: it is checked, has its links planned
// (added to Total and Active), and is marked busy while it works through them,
// advancing the interface's position (dport/target) and appending a per-link
// outcome line to job id. Modules clear concurrently (at most Concurrency on
// the bus at once, daemon-wide). A named interface that is absent, non-Credo,
// not ready or unreadable counts as one failed link; an unscoped run passes
// over such modules silently. It returns the number of links completed, failed
// and blocked by operation_mode.
func (c *Collector) runClearEventLogs(ctx context.Context, id int64, scope model.OpScope, modules []int) (completed, failed, blocked int) {
	named := scope.Interface != "" || len(scope.Interfaces) > 0
	escope := scope.EventScope()
	linksFor := func(info cableInfo) int { return len(c.moduleLinksMatching(info, escope)) }

	res := fanOut(ctx, c, fanOutSpec{job: id, op: model.OpClearEventLogs, links: linksFor}, modules,
		func(ctx context.Context, w *moduleWorker, info cableInfo) linkTally {
			iface := w.iface
			tally := linkTally{w: w}
			links := c.moduleLinksMatching(info, escope)
			c.jobsReg.Update(id, func(j *model.Job) { j.Counts.Active += len(links) })
			sess := newModuleSession(w.transport(), w.module, info)
			for _, l := range links {
				// Honour a cancel request at each link boundary, before touching the
				// next link's CDB.
				label := eventLabel(iface, l.target, l.module)
				if c.jobsReg.CancelRequested(id) {
					c.jobsReg.Record(id, jobs.Result{Iface: iface, Outcome: model.OutcomeCanceled, FromActive: true,
						Reason: "canceled by operator", Stdout: label + ": canceled"})
					continue
				}
				if e := w.clearEventLogLink(ctx, sess, l); e != nil {
					tally.fail(e)
					c.jobsReg.Record(id, jobs.Result{Iface: iface, Outcome: model.OutcomeFailed, FromActive: true,
						Reason: label + ": " + e.Error(), Stdout: label + ": failed: " + e.Error()})
					c.log.Debug("event-log clear failed", "interface", iface, "target", l.target, "far_module", l.module, "err", e)
					continue
				}
				tally.ok++
				c.jobsReg.Record(id, jobs.Result{Iface: iface, Outcome: model.OutcomeSucceeded, FromActive: true,
					Stdout: label + ": completed"})
			}
			return tally
		})
	for _, r := range res {
		switch {
		case r.dropped && r.unavailable:
			if c.recordUnavailable(id, named, r.iface, r.reason) != nil {
				failed++
			}
		case r.dropped:
			blocked += c.recordBlocked(id, max(r.dropCount(linksFor, 1), 1), r.iface, r.reason)
		default:
			completed += r.result.ok
			failed += r.result.failed
		}
	}
	c.log.Info("clear-eventlogs complete", "completed", completed, "failed", failed, "blocked", blocked)
	return completed, failed, blocked
}

// clearEventLogLink clears one module's event log, all three ways clients rely
// on: it wipes the device log, resets the collector's cursor so the next
// capture reads from the oldest entry, and deletes the entries the store
// serves. It runs on the worker, as one bus transaction.
func (w *moduleWorker) clearEventLogLink(ctx context.Context, sess *cdbSession, l moduleLink) error {
	c := w.c
	w.at(l.dport, l.target, "")
	return w.tx(ctx, func() error {
		if err := sess.clearEventLog(ctx, l.remote, l.dport, c.cfg.Attempts); err != nil {
			return err
		}
		w.resetEventCursor(elogKey{iface: w.iface, target: l.target, module: l.module})
		c.store.DeleteEvents(w.iface, l.target, l.module)
		return nil
	})
}

// RunRoutine runs one periodic routine (telemetry, event-log capture, time sync
// or firmware) now, over the interfaces matching scope, as a user job: the same
// body the workers run on their cadence, triggered by the operator and tracked
// with per-link results. It returns the job id and the number of links planned
// from what the workers currently know.
func (c *Collector) RunRoutine(ctx context.Context, op model.OpKind, scope model.OpScope) (int64, int, error) {
	switch op {
	case model.OpTelemetry, model.OpEventCapture, model.OpSyncTime, model.OpFirmware, model.OpAutoShutdown:
	default:
		return 0, 0, fmt.Errorf("unsupported routine %q", op)
	}
	id := c.jobsReg.Start(op, opScopeSummary(scope), model.OpQueued)
	modules := c.matchingModules(scope.MatchesInterface)
	if len(modules) == 0 {
		c.jobsReg.Finish(id, model.OpFailed, "no interfaces match the requested scope")
		return id, 0, fmt.Errorf("no interfaces match the requested scope")
	}
	linksFor := func(info cableInfo) int { return c.routineLinks(op, info) }
	planned := 0
	for _, m := range modules {
		if info, ok := c.worker(m).peek(); ok && info.ready() {
			planned += linksFor(info)
		}
	}
	named := scope.Interface != "" || len(scope.Interfaces) > 0
	runCtx := context.WithoutCancel(ctx)
	go func() {
		res := fanOut(runCtx, c, fanOutSpec{job: id, op: op, links: linksFor}, modules,
			func(ctx context.Context, w *moduleWorker, info cableInfo) linkTally {
				return w.runRoutine(ctx, op, info, func(ok bool, reason string) {
					if ok {
						c.jobsReg.Record(id, jobs.Result{Iface: w.iface, Outcome: model.OutcomeSucceeded})
					} else {
						c.jobsReg.Record(id, jobs.Result{Iface: w.iface, Outcome: model.OutcomeFailed, Reason: reason,
							Stdout: w.iface + ": failed: " + reason})
					}
				})
			})
		var done, failed, blocked int
		for _, r := range res {
			switch {
			case r.dropped && r.unavailable:
				if c.recordUnavailable(id, named, r.iface, r.reason) != nil {
					failed++
				}
			case r.dropped:
				blocked += c.recordBlocked(id, max(r.dropCount(linksFor, 1), 1), r.iface, r.reason)
			default:
				done += r.result.ok
				failed += r.result.failed
			}
		}
		switch {
		case c.jobsReg.CancelRequested(id):
			c.jobsReg.Finish(id, model.OpCanceled, "canceled by operator")
		case failed > 0:
			c.jobsReg.Finish(id, model.OpFailed, fmt.Sprintf("%d links failed", failed))
		case done == 0 && blocked > 0:
			c.jobsReg.Finish(id, model.OpBlocked, "all matched interfaces block user jobs")
		default:
			c.jobsReg.Finish(id, model.OpCompleted, fmt.Sprintf("%d links", done))
		}
	}()
	return id, planned, nil
}

// eventLabel renders a module-level task (event log, time sync) as a short
// human-readable label for job logs, e.g. "swp1 remote module1".
func eventLabel(iface, target string, module int) string {
	return fmt.Sprintf("%s %s module%d", iface, strings.ToLower(target), module)
}

// dportLabel renders a per-datapath task without a side (the rating-score mask)
// for job logs, e.g. "swp1 remote module1 dport2".
func dportLabel(iface, target string, module, dport int) string {
	return fmt.Sprintf("%s %s module%d dport%d", iface, strings.ToLower(target), module, dport)
}

// clearLabel formats one clear-counters link for a job's stdout log; it adds the
// side dimension that event-log labels omit.
func clearLabel(iface, side string, dport int, target string) string {
	return fmt.Sprintf("%s %s dport%d %s", iface, side, dport, target)
}
