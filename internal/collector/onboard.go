// Managed-mode onboarding. The first time a managed collector sees a ready
// ZeroFlap module whose serial is not in its ledger, the module's worker
// onboards it before collecting it: it syncs the module's time, then clears its
// counters, and only then lets the telemetry and event-log routines run. The
// ledger (state.db) keeps every serial onboarded, so a daemon restart, a power
// cycle, a firmware reset or the same module put back does not onboard it
// again.
//
// The switch owns the modules on its cables, so the far ends are cleared too
// when remotes are polled (onboard-far-end, on by default; turned off on one
// switch of a switch-to-switch link). Only the local end decides the outcome:
// a far end that cannot be reached (its host off, the link down) does not hold
// up onboarding. It is recorded as owed in the ledger, and cleared the first
// time a telemetry pass sees it up (onboardFarEnd).
//
// Each onboarding is an automatic job (origin automatic) that stays running
// while it retries with backoff, and gives up after onboardGiveUp: the module
// is then collected anyway, and its serial entered in the ledger marked failed,
// so it is not retried later on a module already being collected. Canceling
// the job skips onboarding: the serial is entered in the ledger (marked
// canceled) and the module is collected as it is. Either way, zf-gnmi clears a
// module only when it first shows up.
//
// An install upgraded from a version without the ledger would otherwise find
// every module new and clear them all at once. Instead each worker adopts the
// module already in place (D14): its serial is entered in the ledger, marked
// adopted, and nothing is cleared. A module put in after that is onboarded.
package collector

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/credosemi/zf-gnmi/internal/jobs"
	"github.com/credosemi/zf-gnmi/internal/model"
	"github.com/credosemi/zf-gnmi/internal/persist"
)

const (
	// onboardGiveUpAfter is how long onboarding retries before it gives up and
	// collects the module anyway (Collector.onboardGiveUp; tests shorten it).
	onboardGiveUpAfter = 10 * time.Minute
	// onboardFirstBackoff is the wait after the first failed attempt; it
	// doubles after each failure, up to the time-sync interval
	// (Collector.onboardBackoff; tests shorten it).
	onboardFirstBackoff = 10 * time.Second
	// onboardTouchEvery is how stale a present serial's last-seen time may get
	// before the worker refreshes it in the ledger.
	onboardTouchEvery = 24 * time.Hour
	// onboardKeep is how long a serial the collector no longer sees stays in
	// the ledger; onboardPruneEvery is how often the ledger is pruned, the
	// first time that long after start so daemon downtime does not age
	// entries out.
	onboardKeep       = 30 * 24 * time.Hour
	onboardPruneEvery = 24 * time.Hour
)

// onboardState is a worker's onboarding progress on its module.
// Worker-owned, like cable.
type onboardState struct {
	pending    bool      // the module's serial is new and onboarding has not finished
	serial     string    // the serial being onboarded
	partNumber string    // its part number, for the ledger
	job        int64     // the onboard job; 0 until the first attempt
	planned    int       // links the job planned (time sync + counter clears)
	first      time.Time // the first attempt, which the give-up time counts from
	next       time.Time // the next attempt is not before this
	attempts   int
}

// onboardSeen is the check's hook for a module it has just characterized ready
// (fresh): a new serial becomes pending, a known one is marked done, and a
// module without a serial is skipped. A module put back while still pending
// (the same serial) carries on where it was. On an upgraded install, the
// module in place is adopted instead (adoptInPlace).
func (w *moduleWorker) onboardSeen() {
	c := w.c
	info := w.cable.info
	sn := info.serial
	if w.adoptInPlace(sn, info.partNumber) {
		return
	}
	if !c.cfg.Managed {
		return
	}
	if w.onboard.pending {
		if w.onboard.serial == sn {
			return
		}
		w.abandonOnboard("module changed before onboarding finished")
	}
	now := time.Now().UTC()
	switch {
	case c.persist == nil:
		// Without a state store the ledger is lost at every restart, and each
		// start would onboard (clear) every module again. Losing onboarding is
		// the lesser harm; Run logs it once.
		c.state.SetOnboarding(w.iface, model.Onboarding{State: model.OnboardSkipped, At: now, Serial: sn,
			Reason: "no state store"})
	case sn == "":
		// Without a serial the module cannot be keyed in the ledger, and
		// onboarding it would clear its counters on every start.
		c.log.Warn("module reports no serial; not onboarded", "interface", w.iface, "module", w.module)
		c.state.SetOnboarding(w.iface, model.Onboarding{State: model.OnboardSkipped, At: now, Reason: "no serial"})
	default:
		if o, ok := c.onboardedLookup(sn, w.iface, info.partNumber); ok {
			reason := ""
			state := model.OnboardDone
			switch {
			case o.Canceled:
				state, reason = model.OnboardSkipped, "canceled by operator"
			case o.Adopted:
				state, reason = model.OnboardSkipped, "adopted"
			case o.Failed:
				state, reason = model.OnboardFailed, o.Reason
			case len(o.FarEndsOwed) > 0 && c.onboardsFarEnd():
				w.farOwed = map[int]bool{}
				for _, m := range o.FarEndsOwed {
					w.farOwed[m] = true
				}
				reason = farOwedReason
			}
			c.state.SetOnboarding(w.iface, model.Onboarding{State: state, At: o.At, Serial: sn, Reason: reason})
			return
		}
		w.farOwed = nil
		w.onboard = onboardState{pending: true, serial: sn, partNumber: info.partNumber}
		c.state.SetOnboarding(w.iface, model.Onboarding{State: model.OnboardPending, At: now, Serial: sn})
		c.log.Info("new module; onboarding pending", "interface", w.iface, "module", w.module, "serial", sn)
	}
}

// adoptInPlace adopts the module in place on an install upgraded from a
// version without the ledger (D14): its serial is entered in the ledger,
// marked adopted, with no time sync job and no clear, so its counters keep
// their history. Each worker adopts at most once, the module it first finds
// ready, and not after the cage's cable changed (adoptClosed). Adoption runs
// whether or not managed mode is on, so turning it on later does not onboard
// the modules that were in place at the upgrade. It reports whether it
// adopted the module.
func (w *moduleWorker) adoptInPlace(serial, partNumber string) bool {
	c := w.c
	if !c.adoptPresent || w.adoptClosed {
		return false
	}
	w.adoptClosed = true
	if serial == "" {
		return false // not keyable: onboardSeen skips it
	}
	if _, ok := c.onboardedLookup(serial, w.iface, partNumber); ok {
		return false // already known (another cage adopted it): onboardSeen reports it
	}
	now := time.Now().UTC()
	c.recordOnboarded(serial, persist.Onboarded{Interface: w.iface, PartNumber: partNumber, At: now, LastSeen: now,
		Adopted: true})
	if c.cfg.Managed {
		c.state.SetOnboarding(w.iface, model.Onboarding{State: model.OnboardSkipped, At: now, Serial: serial,
			Reason: "adopted"})
	}
	c.log.Info("module in place at upgrade adopted; not onboarded", "interface", w.iface, "module", w.module,
		"serial", serial)
	return true
}

// onboardGone is the check's hook for a cable change: a module that is no
// longer the one being onboarded ends its job, and the interface's onboarding
// status is cleared until the next ready module sets it again.
func (w *moduleWorker) onboardGone() {
	w.farOwed = nil
	if !w.c.cfg.Managed {
		return
	}
	if w.onboard.pending && (!w.cable.info.present || w.cable.info.serial != w.onboard.serial) {
		w.abandonOnboard("module removed or changed before onboarding finished")
	}
	w.c.state.SetOnboarding(w.iface, model.Onboarding{})
}

// onboardTick runs onboarding's part of one loop iteration: it honors a cancel
// of the onboard job at any time, and runs an attempt when one is due. It
// reports whether it did anything, so the loop re-evaluates before running a
// routine.
func (w *moduleWorker) onboardTick(ctx context.Context) bool {
	o := &w.onboard
	if !o.pending {
		return false
	}
	if o.job != 0 && w.c.jobsReg.CancelRequested(o.job) {
		w.cancelOnboard()
		return true
	}
	if blocked := w.onboardBlocked(); blocked != "" {
		// A job already started still ends at its give-up time: an interface
		// moved out of a collecting mode, or a module that stopped being ready,
		// must not leave it running for good.
		if o.job != 0 && !time.Now().Before(o.first.Add(w.c.onboardGiveUp)) {
			w.giveUpOnboard(errors.New(blocked))
			return true
		}
		return false
	}
	if time.Now().Before(o.next) {
		return false
	}
	w.onboardStep(ctx)
	return true
}

// onboardBlocked says why an onboarding attempt cannot run now, or "" when it
// can: the interface must be in a collecting mode (D10) and the module ready.
func (w *moduleWorker) onboardBlocked() string {
	switch {
	case !w.currentMode().Collects():
		return fmt.Sprintf("interface in mode %s, which does not collect", w.currentMode())
	case !w.cable.known() || !w.cable.info.ready():
		return "module not ready"
	}
	return ""
}

// onboardStep runs one onboarding attempt and settles its outcome: done,
// retry later, or give up.
func (w *moduleWorker) onboardStep(ctx context.Context) {
	c := w.c
	o := &w.onboard
	info := w.cable.info
	if o.job == 0 {
		o.job = c.jobsReg.StartAutomatic(model.OpOnboard, w.iface)
		o.first = time.Now()
		o.planned = c.onboardSyncPlanned(info) + len(c.onboardClearLinks(info)) + len(c.onboardFarClearLinks(info))
		c.plan(o.job, w.iface, o.planned)
		c.jobsReg.Log(o.job, fmt.Sprintf("%s: onboarding module serial %s", w.iface, o.serial))
	}
	c.state.SetOnboarding(w.iface, model.Onboarding{State: model.OnboardRunning, At: time.Now().UTC(), Serial: o.serial, Job: o.job})
	o.attempts++

	c.state.SetBusy(w.iface, model.OpOnboard)
	out, err := w.onboardAttempt(ctx, info)
	c.state.SetIdle(w.iface)
	if ctx.Err() != nil {
		return // shutting down: the job dies with the process; nothing is recorded, so a restart onboards again
	}
	if err == nil {
		w.finishOnboard(out)
		return
	}
	c.jobsReg.Log(o.job, fmt.Sprintf("%s: attempt %d failed: %v", w.iface, o.attempts, err))
	c.log.Debug("onboarding attempt failed", "interface", w.iface, "module", w.module, "attempt", o.attempts, "err", err)
	if c.jobsReg.CancelRequested(o.job) {
		w.cancelOnboard()
		return
	}
	now := time.Now()
	deadline := o.first.Add(c.onboardGiveUp)
	if !now.Before(deadline) {
		w.giveUpOnboard(err)
		return
	}
	o.next = now.Add(c.onboardRetryDelay(o.attempts))
	if o.next.After(deadline) {
		o.next = deadline // one last attempt at the deadline
	}
	c.state.SetOnboarding(w.iface, model.Onboarding{State: model.OnboardRunning, At: time.Now().UTC(), Serial: o.serial,
		Job: o.job, Reason: fmt.Sprintf("attempt %d failed: %v", o.attempts, err)})
}

// onboardOutcome is what a successful onboarding attempt did to the far ends.
type onboardOutcome struct {
	farSync   linkTally    // the far-end time sync; a miss is left to the periodic sync
	owed      map[int]bool // far-end modules not cleared: cleared when first seen up
	owedLinks int          // their planned clear links
}

// onboardAttempt is one pass of the onboarding sequence: time sync, then a
// counter clear on every local link, then on every far-end link. Telemetry and
// event-log routines stay held back until it succeeds. Only the local end
// decides the outcome: a far end that misses the time sync or its clear is
// reported in the outcome, not as an error.
func (w *moduleWorker) onboardAttempt(ctx context.Context, info cableInfo) (onboardOutcome, error) {
	c := w.c
	local, farEnd, missed := w.onboardTimeSync(ctx, info)
	out := onboardOutcome{farSync: farEnd, owed: map[int]bool{}}
	failed := local.failed + farEnd.failed
	res := model.RoutineResult{At: time.Now().UTC(), OK: local.err == nil && farEnd.err == nil,
		Links: local.ok + farEnd.ok + failed, Failed: failed}
	if local.err != nil {
		res.Reason = local.err.Error()
	} else if farEnd.err != nil {
		res.Reason = farEnd.err.Error()
	}
	c.state.SetRoutine(w.iface, model.OpSyncTime, res)
	if local.failed > 0 {
		return out, fmt.Errorf("time sync: %w", local.err)
	}
	// Every clock is now set: the periodic sync need not repeat it. A far end
	// that missed it keeps its phased slot, where the periodic sync tries it
	// again.
	if iv := c.routineInterval(model.OpSyncTime); iv > 0 && farEnd.err == nil {
		w.nextRoutine[model.OpSyncTime] = time.Now().Add(iv)
	}

	for _, l := range c.onboardClearLinks(info) {
		w.at(l.dport, l.target, l.side)
		if err := w.resetCounterLink(ctx, info, l); err != nil {
			w.taskFailed(err)
			return out, fmt.Errorf("clear counters (%s): %w", clearLabel(w.iface, l.side, l.dport, l.target), err)
		}
	}

	// A far end that missed the time sync is not there: it is owed its clear
	// without a try. One that fails a clear is owed the rest of it.
	if c.onboardsFarEnd() {
		for m := range missed {
			out.owed[m] = true
		}
	}
	for _, l := range c.onboardFarClearLinks(info) {
		m := moduleOf(info, "Remote", l.dport)
		if out.owed[m] {
			out.owedLinks++
			continue
		}
		w.at(l.dport, l.target, l.side)
		if err := w.resetCounterLink(ctx, info, l); err != nil {
			if ctx.Err() != nil {
				return out, ctx.Err()
			}
			c.log.Debug("onboarding: far-end clear failed; owed until it is seen up", "interface", w.iface,
				"far_module", m, "err", err)
			out.owed[m] = true
			out.owedLinks++
		}
	}
	return out, nil
}

// onboardTimeSync syncs the module's clocks for onboarding, the same commands
// as the time-sync routine, and splits the outcome by end. The local end must
// take it: its clear and its event log depend on it. A far end often cannot
// (its other end not cabled yet, the link down, its host off): a failure there
// is returned in farEnd, with the far-end modules it missed in missed, and the
// periodic time sync tries it again.
//
// A 1.0 module has no remote-only command: when remotes are polled it gets
// SET_MODULE_TIME for local + all remotes, and if that fails, one for the
// local end alone, whose result decides local. Every far end counts as missed.
func (w *moduleWorker) onboardTimeSync(ctx context.Context, info cableInfo) (local, farEnd linkTally, missed map[int]bool) {
	c := w.c
	local, farEnd, missed = linkTally{w: w}, linkTally{w: w}, map[int]bool{}
	sess := newModuleSession(w.transport(), w.module, info)
	if sess.v2() {
		setTime := func(target byte) error {
			w.at(0, "Local", "")
			return w.tx(ctx, func() error { return sess.setModuleTime(ctx, target, time.Now().UnixNano(), c.cfg.Attempts) })
		}
		if c.pollsRemote() {
			err := setTime(setTimeAllRemote)
			if err == nil {
				local.ok++
				return local, farEnd, missed
			}
			farEnd.err = fmt.Errorf("%s (telemetry 1.0 set module time, local + all remotes): %w", w.iface, err)
			for _, l := range c.moduleLinksAt(info, "Remote") {
				missed[l.module] = true
			}
			c.log.Debug("onboarding: time sync with the remotes failed; syncing the local end alone",
				"interface", w.iface, "err", err)
		}
		if err := setTime(setTimeLocal); err != nil {
			local.fail(fmt.Errorf("%s (telemetry 1.0 set module time, local): %w", w.iface, err))
			return local, farEnd, missed
		}
		// The one planned link succeeded at the local end: a far-end miss is
		// farEnd.err with no link counted against it.
		local.ok++
		return local, farEnd, missed
	}
	for _, l := range c.onboardSyncLinks(info) {
		w.at(l.dport, l.target, "")
		err := w.tx(ctx, func() error {
			return sess.syncEventLogTime(ctx, l.remote, l.dport, time.Now().UTC().Unix(), c.cfg.Attempts)
		})
		t := &local
		if l.remote {
			t = &farEnd
		}
		if err != nil {
			t.fail(fmt.Errorf("%s: %w", eventLabel(w.iface, l.target, l.module), err))
			if l.remote {
				missed[l.module] = true
			}
			continue
		}
		t.ok++
	}
	return local, farEnd, missed
}

// onboardClearLinks are the local links onboarding clears: both sides of every
// dport, whatever the configured targets and sides (the local end's counters
// exist on both sides whether or not they are collected).
func (c *Collector) onboardClearLinks(info cableInfo) []clearLink {
	return c.onboardClearLinksAt(info, "Local")
}

// onboardFarClearLinks are the far-end links onboarding clears, both sides of
// every dport, when it clears far ends at all (onboardsFarEnd).
func (c *Collector) onboardFarClearLinks(info cableInfo) []clearLink {
	if !c.onboardsFarEnd() {
		return nil
	}
	return c.onboardClearLinksAt(info, "Remote")
}

func (c *Collector) onboardClearLinksAt(info cableInfo, target string) []clearLink {
	var ls []clearLink
	for _, side := range []string{"Media", "Host"} {
		for _, dport := range c.modulePorts(info) {
			ls = append(ls, clearLink{side: side, dport: dport, target: target, remote: target == "Remote",
				media: side == "Media"})
		}
	}
	return ls
}

// onboardsFarEnd reports whether onboarding clears the far ends: on with
// onboard-far-end, when remotes are polled. A configuration that leaves the
// remote end out does not touch it.
func (c *Collector) onboardsFarEnd() bool {
	return c.cfg.OnboardFarEnd && c.pollsRemote()
}

// farOwedReason is the link-state onboarding reason while far ends are owed
// their clear.
const farOwedReason = "far end not cleared yet; cleared when it is seen up"

// onboardFarEnd clears far-end module l.module, owed since onboarding could not
// reach it, now that a telemetry pass has seen it up. Its clock is synced first,
// best effort (the periodic time sync covers a miss). A failure leaves it owed,
// tried again after farEndGap.
func (w *moduleWorker) onboardFarEnd(ctx context.Context, info cableInfo, l moduleLink) {
	c := w.c
	w.farEnd(l.module).lastClear = time.Now()
	sess := newModuleSession(w.transport(), w.module, info)
	w.at(l.dport, "Remote", "")
	_ = w.tx(ctx, func() error {
		if sess.v2() {
			return sess.setModuleTime(ctx, setTimeAllRemote, time.Now().UnixNano(), c.cfg.Attempts)
		}
		return sess.syncEventLogTime(ctx, true, l.dport, time.Now().UTC().Unix(), c.cfg.Attempts)
	})
	for _, cl := range c.onboardFarClearLinks(info) {
		if moduleOf(info, "Remote", cl.dport) != l.module {
			continue
		}
		w.at(cl.dport, cl.target, cl.side)
		if err := w.resetCounterLink(ctx, info, cl); err != nil {
			c.log.Debug("far-end onboarding clear failed; tried again later", "interface", w.iface,
				"far_module", l.module, "err", err)
			return
		}
	}
	delete(w.farOwed, l.module)
	if len(w.farOwed) == 0 {
		if ls, ok := c.state.Get(w.iface); ok && ls.Onboarding.Reason == farOwedReason {
			o := ls.Onboarding
			o.Reason = ""
			c.state.SetOnboarding(w.iface, o)
		}
	}
	serial := w.cable.info.serial
	c.setFarEndsOwed(serial, w.farOwed)
	c.log.Info("far end cleared, owed since onboarding", "interface", w.iface, "module", w.module,
		"far_module", l.module, "serial", serial)
}

// onboardSyncLinks are the 0.8 links onboarding syncs the time on: the local
// end always (its clear and event log depend on it), and the remote ends when
// they are polled.
func (c *Collector) onboardSyncLinks(info cableInfo) []moduleLink {
	links := c.moduleLinksAt(info, "Local")
	if c.pollsRemote() {
		links = append(links, c.moduleLinksAt(info, "Remote")...)
	}
	return links
}

// onboardSyncPlanned is the time sync's share of the job's planned links: one
// SET_MODULE_TIME on 1.0, one per module link on 0.8.
func (c *Collector) onboardSyncPlanned(info cableInfo) int {
	if info.dialect() == dialectV2 {
		return 1
	}
	return len(c.onboardSyncLinks(info))
}

// onboardRetryDelay is the wait after attempt n failed: onboardBackoff,
// doubling with each failure, capped at the time-sync interval (or at the
// first backoff when time sync is off).
func (c *Collector) onboardRetryDelay(n int) time.Duration {
	d := c.onboardBackoff
	limit := max(c.cfg.TimeSyncInterval, c.onboardBackoff)
	for i := 1; i < n && d < limit; i++ {
		d *= 2
	}
	return min(d, limit)
}

// finishOnboard records a successful onboarding: the serial goes in the
// ledger, the job completes, and collection starts. Far ends that missed the
// time sync or their clear do not fail it: their links are recorded failed and
// the job's detail says so. The periodic time sync tries their clocks again,
// and the far ends owed a clear are recorded in the ledger and cleared when
// first seen up.
func (w *moduleWorker) finishOnboard(out onboardOutcome) {
	c := w.c
	o := w.onboard
	now := time.Now().UTC()
	owed := owedList(out.owed)
	c.recordOnboarded(o.serial, persist.Onboarded{Interface: w.iface, PartNumber: o.partNumber, At: now, LastSeen: now,
		FarEndsOwed: owed})
	w.farOwed = nil
	if len(owed) > 0 {
		w.farOwed = out.owed
	}
	detail := fmt.Sprintf("serial %s onboarded", o.serial)
	stdout := fmt.Sprintf("%s: onboarded (time synced, counters cleared)", w.iface)
	if out.farSync.err != nil {
		detail += "; far-end time sync failed, left to the periodic sync"
		stdout += fmt.Sprintf("; far-end time sync failed, left to the periodic sync: %v", out.farSync.err)
	}
	if len(owed) > 0 {
		detail += fmt.Sprintf("; far-end modules %v not cleared, cleared when seen up", owed)
		stdout += fmt.Sprintf("; far-end modules %v not reached, cleared when seen up", owed)
	}
	if out.farSync.failed > 0 {
		c.jobsReg.Record(o.job, jobs.Result{Iface: w.iface, Outcome: model.OutcomeFailed, N: out.farSync.failed,
			Reason: "far-end time sync: " + out.farSync.err.Error()})
	}
	if out.owedLinks > 0 {
		c.jobsReg.Record(o.job, jobs.Result{Iface: w.iface, Outcome: model.OutcomeFailed, N: out.owedLinks,
			Reason: "far end not reached; cleared when seen up"})
	}
	c.jobsReg.Record(o.job, jobs.Result{Iface: w.iface, Outcome: model.OutcomeSucceeded,
		N: o.planned - out.farSync.failed - out.owedLinks, Stdout: stdout})
	c.jobsReg.Finish(o.job, model.OpCompleted, detail)
	reason := ""
	if len(owed) > 0 {
		reason = farOwedReason
	}
	c.state.SetOnboarding(w.iface, model.Onboarding{State: model.OnboardDone, At: now, Serial: o.serial, Job: o.job,
		Reason: reason})
	c.log.Info("module onboarded", "interface", w.iface, "module", w.module, "serial", o.serial, "attempts", o.attempts)
	w.onboard = onboardState{}
}

// giveUpOnboard ends onboarding that kept failing: the job fails, the module
// is collected as it is, and its serial goes in the ledger marked failed. The
// give-up is final: neither a reset nor a restart retries it, since by then the
// module's counters are production history. An operator can onboard it by hand
// (zfctl time sync and telemetry clear).
func (w *moduleWorker) giveUpOnboard(err error) {
	c := w.c
	o := w.onboard
	reason := fmt.Sprintf("gave up after %d attempts: %v", o.attempts, err)
	now := time.Now().UTC()
	c.recordOnboarded(o.serial, persist.Onboarded{Interface: w.iface, PartNumber: o.partNumber, At: now, LastSeen: now,
		Failed: true, Reason: reason})
	c.jobsReg.Record(o.job, jobs.Result{Iface: w.iface, Outcome: model.OutcomeFailed, N: o.planned, Reason: reason,
		Stdout: w.iface + ": " + reason})
	c.jobsReg.Finish(o.job, model.OpFailed, reason+"; collected without onboarding")
	c.state.SetOnboarding(w.iface, model.Onboarding{State: model.OnboardFailed, At: now, Serial: o.serial,
		Job: o.job, Reason: reason})
	c.log.Warn("onboarding failed; collecting the module anyway", "interface", w.iface, "module", w.module,
		"serial", o.serial, "err", err)
	w.onboard = onboardState{}
}

// cancelOnboard skips onboarding at the operator's request: the serial goes in
// the ledger marked canceled, so it is not onboarded again, and the module is
// collected as it is.
func (w *moduleWorker) cancelOnboard() {
	c := w.c
	o := w.onboard
	now := time.Now().UTC()
	c.recordOnboarded(o.serial, persist.Onboarded{Interface: w.iface, PartNumber: o.partNumber, At: now, LastSeen: now,
		Canceled: true})
	c.jobsReg.Log(o.job, w.iface+": canceled by operator; collected without onboarding")
	c.jobsReg.CancelRemaining(o.job)
	c.jobsReg.Finish(o.job, model.OpCanceled, "canceled by operator; collected without onboarding")
	c.state.SetOnboarding(w.iface, model.Onboarding{State: model.OnboardSkipped, At: now, Serial: o.serial, Job: o.job,
		Reason: "canceled by operator"})
	c.log.Info("onboarding canceled by operator", "interface", w.iface, "module", w.module, "serial", o.serial)
	w.onboard = onboardState{}
}

// abandonOnboard ends onboarding for a module that left before it finished.
// Its serial stays out of the ledger: if it comes back, it is onboarded then.
func (w *moduleWorker) abandonOnboard(reason string) {
	c := w.c
	o := w.onboard
	if o.job != 0 {
		c.jobsReg.Record(o.job, jobs.Result{Iface: w.iface, Outcome: model.OutcomeFailed, N: o.planned, Reason: reason,
			Stdout: w.iface + ": " + reason})
		c.jobsReg.Finish(o.job, model.OpFailed, reason)
	}
	c.log.Info("onboarding abandoned", "interface", w.iface, "module", w.module, "serial", o.serial, "reason", reason)
	w.onboard = onboardState{}
}

// onboardedLookup reports whether serial is in the ledger. A present serial's
// last-seen time (and the interface it is in) is refreshed when it is stale,
// so a module that stays in place is never pruned.
func (c *Collector) onboardedLookup(serial, iface, partNumber string) (persist.Onboarded, bool) {
	c.persistMu.Lock()
	o, ok := c.onboarded[serial]
	if !ok {
		c.persistMu.Unlock()
		return o, false
	}
	now := time.Now().UTC()
	if now.Sub(o.LastSeen) < onboardTouchEvery && o.Interface == iface {
		c.persistMu.Unlock()
		return o, true
	}
	o.LastSeen, o.Interface = now, iface
	if partNumber != "" {
		o.PartNumber = partNumber
	}
	c.onboarded[serial] = o
	c.persistMu.Unlock()
	if err := c.persist.SetOnboarded(map[string]persist.Onboarded{serial: o}); err != nil {
		c.log.Warn("state store: onboarding ledger write failed", "serial", serial, "err", err)
	}
	return o, true
}

// recordOnboarded enters serial in the ledger and writes it through to the
// state store. A failed write is logged; the serial is still known until the
// daemon restarts.
func (c *Collector) recordOnboarded(serial string, o persist.Onboarded) {
	c.persistMu.Lock()
	c.onboarded[serial] = o
	c.persistMu.Unlock()
	if err := c.persist.SetOnboarded(map[string]persist.Onboarded{serial: o}); err != nil {
		c.log.Warn("state store: onboarding ledger write failed; onboarded but not persisted", "serial", serial, "err", err)
	}
}

// setFarEndsOwed records in serial's ledger entry the far ends still owed their
// clear, and writes it through to the state store.
func (c *Collector) setFarEndsOwed(serial string, owed map[int]bool) {
	c.persistMu.Lock()
	o, ok := c.onboarded[serial]
	if ok {
		o.FarEndsOwed = owedList(owed)
		c.onboarded[serial] = o
	}
	c.persistMu.Unlock()
	if !ok {
		return
	}
	if err := c.persist.SetOnboarded(map[string]persist.Onboarded{serial: o}); err != nil {
		c.log.Warn("state store: onboarding ledger write failed", "serial", serial, "err", err)
	}
}

// owedList is owed's far-end modules in order; nil when there are none.
func owedList(owed map[int]bool) []int {
	if len(owed) == 0 {
		return nil
	}
	return slices.Sorted(maps.Keys(owed))
}

// pruneOnboarded drops serials not seen for onboardKeep from the ledger.
func (c *Collector) pruneOnboarded(now time.Time) {
	held := c.heldSerials()
	c.persistMu.Lock()
	var gone []string
	for sn, o := range c.onboarded {
		// A serial its interface still holds stays, though its last-seen time
		// is old: the check that refreshes it does not run in mode down.
		if now.Sub(o.LastSeen) > onboardKeep && held[o.Interface] != sn {
			gone = append(gone, sn)
			delete(c.onboarded, sn)
		}
	}
	c.persistMu.Unlock()
	if len(gone) == 0 {
		return
	}
	if err := c.persist.DeleteOnboarded(gone...); err != nil {
		c.log.Warn("state store: onboarding ledger prune failed", "serials", len(gone), "err", err)
		return
	}
	c.log.Info("onboarding ledger pruned", "serials", len(gone))
}

// heldSerials maps each interface to the serial of the module its worker last
// characterized there (peek), for interfaces with a present module.
func (c *Collector) heldSerials() map[string]string {
	c.mu.Lock()
	workers := make([]*moduleWorker, 0, len(c.workers))
	for _, w := range c.workers {
		workers = append(workers, w)
	}
	c.mu.Unlock()
	held := make(map[string]string, len(workers))
	for _, w := range workers {
		if info, ok := w.peek(); ok && info.present && info.serial != "" {
			held[w.iface] = info.serial
		}
	}
	return held
}

// pruneOnboardedLoop prunes the ledger every onboardPruneEvery while the
// collector runs, the first time that long after start.
func (c *Collector) pruneOnboardedLoop(ctx context.Context) {
	t := time.NewTicker(onboardPruneEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			c.pruneOnboarded(now.UTC())
		}
	}
}
