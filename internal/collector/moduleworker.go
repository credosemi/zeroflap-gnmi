package collector

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/credosemi/zf-gnmi/internal/model"
)

// task is one piece of work for one module: everything a job does on that
// module, run to completion by the module's worker. A job fans out one task per
// module it touches and waits on each task's done channel.
type task struct {
	job int64        // job-registry id; 0 for an unregistered caller
	op  model.OpKind // what the task does; shown as the interface's busy operation
	// run performs the work on the module, which the worker has established is
	// a characterized ZeroFlap module (info) unless the task is bookkeeping. It
	// runs on the worker goroutine, so it may use the module's registers and
	// the worker's own state freely; it must return promptly once ctx ends.
	run func(ctx context.Context, w *moduleWorker, info cableInfo)
	// onDrop, if set, is called instead of run when the task will never run:
	// its interface's mode does not allow it, the module is not a usable Credo
	// cable, or the collector stopped. unavailable distinguishes the module
	// case from the others.
	onDrop func(reason string, unavailable bool)
	// links, if set, is how many links run will work on the module; the worker
	// plans them on the job just before run (it knows the module by then) so
	// the job's progress has a denominator. planned records how many it did.
	links   func(info cableInfo) int
	planned int
	// bookkeeping marks a task that touches no hardware (set-mode, sync): it
	// runs regardless of the interface's operation_mode and of what is in the
	// cage, and gets a zero cableInfo.
	bookkeeping bool
	// disruptive marks a task that can take the link down or change how the
	// module runs: it runs only on an interface whose mode allows disruptive
	// actions (debug), and is dropped as blocked otherwise.
	disruptive bool
	done       chan struct{} // closed once run or onDrop has returned
}

func newTask(job int64, op model.OpKind, run func(ctx context.Context, w *moduleWorker, info cableInfo)) *task {
	return &task{job: job, op: op, run: run, done: make(chan struct{})}
}

// wait blocks until the task has run or been dropped.
func (u *task) wait() { <-u.done }

// moduleWorker owns one module. It is the only goroutine that touches the
// module's registers, so a module's transactions are serial by construction:
// there is no module lock and no interface gate.
//
// Everything periodic is the worker's own. It keeps the module characterized:
// it reads the identity (presence, part number, serial) every identity TTL,
// and when a ready ZeroFlap module appears -- new, swapped or powered up --
// captures its static data (firmware revisions, dialect, datapaths) once and
// caches it until the identity changes. In a collecting mode it then runs the
// periodic routines (telemetry, event-log capture, time sync) on their own
// cadences, each module on its own phase, recording each routine's outcome in
// the link-state view, and re-reads the firmware of a far end the telemetry
// routine sees come back. There are no background jobs: a routine is not a job, it
// is what owning a module means.
//
// Operator actions arrive as tasks on one queue and run ahead of any routine
// that is due; a routine in flight finishes first. A task runs only on a module the
// worker has established is a ready ZeroFlap module, and is otherwise dropped as
// unavailable. A task or routine that fails at the transport level (the module
// stopped answering) expires the identity so the loop re-reads just page 0
// next; the same cable keeps its static cache, a different or missing one goes
// through the full transition. The worker is silent only in mode "down".
//
// The daemon-wide bus budget is still shared: every transaction goes through
// tx, which takes one of the collector's op slots.
type moduleWorker struct {
	c      *Collector
	module int
	iface  string

	tasks chan *task

	stopped chan struct{} // closed when the loop has exited and drained

	// nextRoutine is when each periodic routine is next due, measured start to
	// start. Zero = due now (on the first opportunity after the module is
	// ready); the first routine of each kind is phased by module so 64 workers
	// do not start together.
	nextRoutine map[model.OpKind]time.Time

	// Worker-owned module state. Only the worker goroutine touches these, so
	// they need no lock: cable is the module's cached characterization (see
	// cablePolicy.check), elogCursors the per-link event-log resume state.
	cable        cableEntry
	elogCursors  map[elogKey]elogCursor
	cursorLoaded map[elogKey]struct{}
	// farEnds is what the telemetry routine has seen of each far-end module, by
	// far-end module index, to re-read the firmware of one that comes back
	// (farend.go).
	farEnds map[int]*farEnd
	// onboard is managed-mode onboarding's progress on this module (onboard.go).
	onboard onboardState
	// farOwed are the far-end modules of the onboarded module still owed their
	// onboarding clear, by far-end module index: cleared when first seen up
	// (onboardFarEnd). Mirrors the ledger entry's FarEndsOwed.
	farOwed map[int]bool
	// adoptClosed ends this worker's adoption window (Collector.adoptPresent):
	// set once the module that was in place has been adopted, or the cage's
	// cable changed. Worker-owned.
	adoptClosed bool

	// known is cable's last usable characterization, published for readers off
	// the worker (a job tallying a module it skipped). nil until first known.
	known atomic.Pointer[cableInfo]

	// invalidate asks the worker to re-read identity at its next check instead
	// of waiting out the identity TTL. The presence poller sets it when a cheap
	// platform signal (sx_core present, carrier_changes) changes.
	invalidate atomic.Bool

	// asdDue asks the worker to run the auto-shutdown routine at its next
	// opportunity rather than at its next interval: set when the interface's
	// desired value changes (asdRunNow).
	asdDue atomic.Bool
	// asdForced (worker-owned) lets the next auto-shutdown routine run although
	// its schedule is disabled; set from asdDue, cleared when it runs. The
	// module-ready trigger does not set it: with the schedule off there is no
	// automatic re-apply, only the operator's.
	asdForced bool

	// mode is the interface's operation_mode: the worker's own gate, written
	// only by the set-mode task on this worker. It is mirrored into the
	// link-state registry for the gNMI view. Atomic because jobs read it off
	// the worker.
	mode atomic.Pointer[model.OperationMode]
}

func newModuleWorker(c *Collector, module int) *moduleWorker {
	w := &moduleWorker{
		c:            c,
		module:       module,
		iface:        c.ifaceName(module),
		tasks:        make(chan *task, 16),
		stopped:      make(chan struct{}),
		nextRoutine:  map[model.OpKind]time.Time{},
		elogCursors:  map[elogKey]elogCursor{},
		cursorLoaded: map[elogKey]struct{}{},
		farEnds:      map[int]*farEnd{},
	}
	// Start in the mode link state records for the interface (an operator may
	// have set it before this worker was built); Mode defaults to ModeDefault.
	w.setMode(c.state.Mode(w.iface))
	return w
}

// transport is the register transport this module's tasks read and write
// through: the collector's, set before any task runs.
func (w *moduleWorker) transport() registerTransport { return w.c.transport }

// currentMode is the interface's operation_mode. Safe from any goroutine.
func (w *moduleWorker) currentMode() model.OperationMode { return *w.mode.Load() }

// setMode records a new operation_mode for the interface and mirrors it to
// the link-state view. It runs on the worker (the set-mode task) so it orders
// against this interface's other tasks.
func (w *moduleWorker) setMode(m model.OperationMode) {
	w.mode.Store(&m)
	w.c.state.SetMode(w.iface, m)
	w.publishPlaceholder()
}

// restoreMode applies a mode loaded before worker startup without reading
// worker-owned cable state from the restoring goroutine.
func (w *moduleWorker) restoreMode(m model.OperationMode) {
	w.mode.Store(&m)
}

// submit queues a task, waiting for room if the queue is full, or drops it
// when ctx ends first or the worker has stopped. It reports whether the task
// was queued.
func (w *moduleWorker) submit(ctx context.Context, u *task) bool {
	select {
	case <-w.stopped:
		w.drop(u, "collector stopped")
		return false
	default:
	}
	select {
	case w.tasks <- u:
		return true
	case <-w.stopped:
		w.drop(u, "collector stopped")
		return false
	case <-ctx.Done():
		w.drop(u, "canceled")
		return false
	}
}

// loopTick is how long an idle worker sleeps between looks at its module. It
// bounds the lateness of any periodic work to half a second, which against
// cadences of 15 s and up is nothing, and keeps the loop free of any
// next-deadline arithmetic: every iteration simply re-evaluates what is due.
// A task arriving wakes the worker at once.
const loopTick = 500 * time.Millisecond

// loop runs the worker until ctx ends: it keeps the module characterized
// (check), runs operator tasks as they arrive, and runs the periodic routines
// as they come due, then drops whatever is still queued so no job waits
// forever on a task that will never run.
//
// Each iteration first brings the module up to date (check), then takes a
// task if one is waiting, else runs the routine that is most overdue, else
// sleeps for loopTick or until a task arrives. Tasks therefore go ahead of routines,
// and a routine never runs while a task is queued.
func (w *moduleWorker) loop(ctx context.Context) {
	defer close(w.stopped)
	defer w.drain()
	tick := time.NewTicker(loopTick)
	defer tick.Stop()
	for ctx.Err() == nil {
		w.check(ctx)
		if w.asdDue.Swap(false) {
			// Zero is "due now": dueRoutine still waits for a ready module in a
			// collecting mode, and lets queued tasks go first. asdForced runs it
			// once even with the auto-shutdown schedule disabled: an operator's
			// set is applied whatever the periodic check is doing.
			w.nextRoutine[model.OpAutoShutdown] = time.Time{}
			w.asdForced = true
		}

		select {
		case u := <-w.tasks:
			w.exec(ctx, u)
			continue
		default:
		}
		// A new module is onboarded before any routine reads it.
		if w.onboardTick(ctx) {
			continue
		}
		if op, ok := w.dueRoutine(); ok {
			w.routine(ctx, op)
			continue
		}
		select {
		case u := <-w.tasks:
			w.exec(ctx, u)
		case <-tick.C:
		case <-ctx.Done():
			return
		}
	}
}

// dueRoutine returns the periodic routine most overdue on a module the worker
// is collecting from, if any is due.
func (w *moduleWorker) dueRoutine() (model.OpKind, bool) {
	if !w.currentMode().Collects() || !w.cable.known() || !w.cable.info.ready() {
		return "", false
	}
	now := time.Now()
	var pick model.OpKind
	var pickAt time.Time
	for _, op := range routineKinds {
		if !w.c.routineEnabled(op) && !(op == model.OpAutoShutdown && w.asdForced) {
			continue
		}
		if w.onboard.pending && (op == model.OpTelemetry || op == model.OpEventCapture) {
			continue // nothing is collected before the module is onboarded
		}
		at := w.nextRoutine[op]
		if at.After(now) {
			continue
		}
		if pick == "" || at.Before(pickAt) {
			pick, pickAt = op, at
		}
	}
	return pick, pick != ""
}

// routine runs one periodic routine on the module, records its outcome in the
// link-state view, and schedules the next one. The next run is set from this
// one's start, so the cadence does not drift by however long the routine
// takes. A module that is not ready when the routine comes due (the check saw
// it leave) is skipped; the next check brings it back.
func (w *moduleWorker) routine(ctx context.Context, op model.OpKind) {
	interval := w.c.routineInterval(op)
	w.nextRoutine[op] = time.Now().Add(interval)
	if op == model.OpAutoShutdown {
		w.asdForced = false
	}
	if !w.cable.known() || !w.cable.info.ready() {
		return
	}
	info := w.cable.info
	w.c.state.SetBusy(w.iface, op)
	tally := w.runRoutine(ctx, op, info, nil)
	w.c.state.SetIdle(w.iface)
	res := model.RoutineResult{At: time.Now().UTC(), OK: tally.failed == 0, Links: tally.ok + tally.failed, Failed: tally.failed}
	if tally.err != nil {
		res.Reason = tally.err.Error()
	}
	w.c.state.SetRoutine(w.iface, op, res)
	w.c.counters.routine(op, tally)
}

// phase staggers a module's first routine of each kind so 64 workers starting
// together spread their first reads over the interval rather than bursting.
func (w *moduleWorker) phase() {
	n, _ := parseModuleRange(w.c.cfg.ModuleRange)
	count := max(len(n), 1)
	now := time.Now()
	for _, op := range routineKinds {
		if iv := w.c.routineInterval(op); iv > 0 {
			w.nextRoutine[op] = now.Add(time.Duration(int64(iv) * int64(w.module%count) / int64(count)))
		}
	}
}

// check brings the module's characterization up to date if it is due: reads
// identity (and, for a new, swapped or powered-up ZeroFlap module, its static
// data), publishes the result, and handles a change of cable. It is a no-op
// in mode "down" and when nothing is due.
func (w *moduleWorker) check(ctx context.Context) {
	if w.currentMode() == model.ModeDown {
		return
	}
	if w.invalidate.Swap(false) {
		w.cable.stale = true
	}
	if w.c.cable.due(w.cable, time.Now()) > 0 {
		return
	}
	if w.c.transport == nil {
		return
	}
	before := w.cable
	var read, fresh bool
	var err error
	w.cable, read, fresh, err = w.c.cable.check(ctx, w.transport(), w.module, w.cable, w.tx)
	if !read {
		return
	}
	w.publish()
	inv := inventoryOf(w.cable.info, err != nil)
	if err == nil && inv.Present && inv.State == model.ModuleFault {
		// A faulted module says why in byte 41; 0x26 is its own auto-shutdown.
		if cause, ferr := w.readFaultCause(ctx); ferr == nil {
			inv.FaultCause = cause
			if cause == model.FaultCauseAutoShutdown && before.info.state != model.ModuleFault {
				w.c.log.Warn("module shut itself down (auto-shutdown)", "interface", w.iface, "module", w.module)
			}
		} else {
			w.c.log.Debug("fault cause read failed", "interface", w.iface, "module", w.module, "err", ferr)
		}
	}
	w.c.state.SetInventory(w.iface, inv)
	if err != nil {
		w.c.log.Debug("module check failed", "interface", w.iface, "module", w.module, "err", err)
		return
	}
	if swapped(before, w.cable) {
		// A different cable (or none) is in the cage: anything remembered about
		// the old one is meaningless.
		w.elogCursors = map[elogKey]elogCursor{}
		w.cursorLoaded = map[elogKey]struct{}{}
		w.c.deleteInterfaceEventCursors(w.iface)
		w.c.store.DropInterface(w.iface)
		// A cable put in after the upgrade is new to this switch: it is
		// onboarded, not adopted.
		w.adoptClosed = true
		w.onboardGone()
	}
	if !w.cable.info.present {
		w.adoptClosed = true // nothing in place to adopt
	}
	if before.info != w.cable.info || swapped(before, w.cable) {
		w.c.log.Info("module", "interface", w.iface, "state", probeLabel(w.iface, inv, false))
	}
	// Static data is captured once per cable, when it is first characterized
	// ready; a state-TTL refresh or a re-read after a transport failure of the
	// same cable does not repeat it.
	if fresh {
		w.captureStatic(ctx)
		w.phase()
		// A module seen becoming ready (inserted, powered up, or reset by a
		// firmware job, which blanks the cable) has lost its auto-shutdown
		// setting: what was last read no longer holds, and the routine
		// re-applies it right away instead of at its phased slot. A reset the
		// check does not see (back to ready between two identity reads, same
		// cable) is not fresh; the periodic routine catches it within its
		// interval.
		w.c.state.SetAutoShutdownActual(w.iface, model.ASDUnknown)
		w.nextRoutine[model.OpAutoShutdown] = time.Time{}
		// Managed mode: a serial seen for the first time is onboarded before
		// it is collected (onboard.go).
		w.onboardSeen()
		// A module seen becoming ready may have lost power, and with it its
		// clock (a switch reboot resets every module), so its event-log
		// entries would be stamped 1970 until its phased slot up to an
		// interval away. Sync it now, unless onboarding is about to.
		if !w.onboard.pending {
			w.nextRoutine[model.OpSyncTime] = time.Time{}
		}
	} else if w.c.cfg.Managed && !w.onboard.pending && w.cable.info.ready() && w.cable.info.serial != "" {
		// Keep a present module's ledger entry fresh, so a prune never drops it.
		w.c.onboardedLookup(w.cable.info.serial, w.iface, w.cable.info.partNumber)
	}
	w.publishPlaceholder()
}

// publishPlaceholder keeps the interface's telemetry rows honest when there is
// nothing to read: a module that is not a ready ZeroFlap module, or an interface
// whose mode does not collect, shows one row whose status says why. A ready
// module in a collecting mode is left to its telemetry routine.
func (w *moduleWorker) publishPlaceholder() {
	var status string
	switch {
	case !w.currentMode().Collects():
		status = string(w.currentMode())
	case w.cable.err != nil:
		status = "read error"
	case !w.cable.known():
		return
	case !w.cable.info.ready():
		status = invalidReason(w.cable.info)
	case w.onboard.pending:
		status = "onboarding"
	default:
		return
	}
	w.c.store.SetInterface(w.iface, []model.Sample{w.placeholderSample(status)})
}

// swapped reports whether the module's identity changed between two checks:
// a cable appeared, disappeared, or was replaced by another.
func swapped(before, after cableEntry) bool {
	if before.identityAt.IsZero() {
		return false // first characterization: nothing to forget
	}
	return before.info.present != after.info.present ||
		before.info.partNumber != after.info.partNumber ||
		before.info.serial != after.info.serial
}

// captureStatic reads a freshly characterized ready module's static data --
// firmware revisions for every configured target -- and publishes it. Static
// data is captured once per cable; it is re-read only when the identity
// changes or the operator forces a recheck (a far end's firmware also when it
// comes back: farend.go). What was seen of the far ends is forgotten: they
// may be other modules now.
func (w *moduleWorker) captureStatic(ctx context.Context) {
	c := w.c
	info := w.cable.info
	w.farEnds = map[int]*farEnd{}
	for _, target := range c.firmwareTargets() {
		if err := c.captureFirmware(ctx, w, target, info); err != nil {
			c.log.Debug("firmware capture failed", "interface", w.iface, "module", w.module, "target", target, "err", err)
			continue
		}
		c.log.Debug("firmware captured", "interface", w.iface, "module", w.module, "target", firmwareTargetLabel(target))
	}
}

// taskFailed is called by tasks for an error from the module. A
// transport-level failure (the module did not answer) marks the identity stale
// so the loop re-reads it before the next task -- without forgetting the
// cable, so a module that answers again unchanged is not recaptured as new; a
// CDB status or reply error means the module is present and talking, so it is
// left alone.
func (w *moduleWorker) taskFailed(err error) {
	var te *transportError
	if errors.As(err, &te) {
		w.cable.stale = true
	}
}

func (w *moduleWorker) drain() {
	for {
		select {
		case u := <-w.tasks:
			w.drop(u, "collector stopped")
		default:
			return
		}
	}
}

func (w *moduleWorker) drop(u *task, reason string) {
	defer close(u.done)
	if u.onDrop != nil {
		u.onDrop(reason, false)
	}
}

// dropUnavailable drops a task whose module is not a usable ZeroFlap module.
func (w *moduleWorker) dropUnavailable(u *task, reason string) {
	defer close(u.done)
	if u.onDrop != nil {
		u.onDrop(reason, true)
	}
}

// exec runs one task: enforce operation_mode, require a characterized module,
// then run.
//
// This is where operation_mode is enforced for operator actions: a task whose
// interface is down when the worker reaches it is dropped, whatever the
// submitting job concluded earlier. Tasks on one interface run in submission
// order, so a set-mode submitted before a job's task has taken effect by the
// time that task is dequeued, and one submitted after it has not.
//
// A hardware task runs only against a module the loop's check has established
// is a ready ZeroFlap module (the check ran just before this dequeue, see loop);
// otherwise it is dropped as unavailable with the reason.
//
// The first user task of a job to run moves the job from queued/waiting to
// running; the link-state view shows the worker busy with the task's operation
// while it runs (set-mode is bookkeeping, not a hardware operation, and does
// not show).
func (w *moduleWorker) exec(ctx context.Context, u *task) {
	if !u.bookkeeping && !w.currentMode().AllowsOps() {
		w.drop(u, userBlockedReason(w.currentMode()))
		return
	}
	if u.disruptive && !w.currentMode().AllowsDisruptive() {
		w.drop(u, disruptiveBlockedReason(w.currentMode()))
		return
	}
	if u.job != 0 {
		w.c.jobsReg.Update(u.job, func(j *model.Job) {
			if j.State == model.OpQueued {
				j.State = model.OpRunning
			}
		})
	}
	var info cableInfo
	if !u.bookkeeping {
		if w.cable.identityAt.IsZero() && w.cable.err == nil {
			// Never characterized (the loop's check had no transport yet):
			// establish the module now rather than drop a task on a module nobody
			// has looked at.
			w.check(ctx)
		}
		if w.cable.err != nil || !w.cable.known() || !w.cable.info.ready() {
			w.dropUnavailable(u, unavailableReason(w.cable.info, w.cable.err))
			return
		}
		info = w.cable.info
		if u.links != nil && u.job != 0 {
			u.planned = u.links(info)
			w.c.plan(u.job, w.iface, u.planned)
		}
		w.c.state.SetBusy(w.iface, u.op)
		defer w.c.state.SetIdle(w.iface)
	}
	defer close(u.done)
	u.run(ctx, w, info)
}

// at records where within the module the running task currently is, for the
// link-state view.
func (w *moduleWorker) at(dport int, target, side string) {
	w.c.state.SetAt(w.iface, dport, target, side)
}

// tx runs one bus transaction on the module: it takes a daemon-wide op slot
// (acquireOp) for the duration of fn. Serialisation against other transactions
// on this module is implicit -- only the worker goroutine calls tx -- so it
// never waits on anything but the slot, and a slot holder can always finish.
func (w *moduleWorker) tx(ctx context.Context, fn func() error) error {
	release, err := w.c.acquireOp(ctx)
	if err != nil {
		return err
	}
	defer release()
	return fn()
}

// eventCursor returns the last-read event-log id for a link, or -1 (read from
// oldest) if the link has not been captured yet.
func (w *moduleWorker) eventCursor(k elogKey) int {
	if v, ok := w.elogCursors[k]; ok {
		return v.uid
	}
	return -1
}

func (w *moduleWorker) setEventCursor(k elogKey, v int, serial, remoteSerial string) {
	if v < 0 {
		return
	}
	prev := w.elogCursors[k]
	if remoteSerial == "" {
		remoteSerial = prev.remoteSerial
	}
	w.cursorLoaded[k] = struct{}{}
	next := elogCursor{uid: v, serial: serial, remoteSerial: remoteSerial}
	w.elogCursors[k] = next
	w.c.saveEventCursor(k, next)
}

// publish records cable's characterization for off-worker readers.
func (w *moduleWorker) publish() {
	if w.cable.known() {
		info := w.cable.info
		w.known.Store(&info)
	} else {
		w.known.Store(nil)
	}
}

// peek returns the module's last known characterization without touching the
// worker or the wire. ok is false when the module has never been characterized
// (or its last check is a held read error). Safe from any goroutine.
func (w *moduleWorker) peek() (cableInfo, bool) {
	if p := w.known.Load(); p != nil {
		return *p, true
	}
	return cableInfo{}, false
}

// resetEventCursor drops a link's cursor so the next capture reads from the
// oldest entry, used after the device buffer has been wiped.
func (w *moduleWorker) resetEventCursor(k elogKey) {
	delete(w.elogCursors, k)
	w.cursorLoaded[k] = struct{}{}
	w.c.deleteEventCursor(k)
}

// startWorkers starts a worker for every module in range under the run
// context, so a request arriving before any job has touched a module finds
// its worker already bound to the right lifetime.
func (c *Collector) startWorkers() {
	candidates, err := parseModuleRange(c.cfg.ModuleRange)
	if err != nil {
		return
	}
	for _, m := range candidates {
		c.worker(m)
	}
}

// worker returns module m's worker, starting it on first use under the
// collector's run context (tests and requests racing Run).
func (c *Collector) worker(m int) *moduleWorker {
	c.mu.Lock()
	defer c.mu.Unlock()
	w := c.workers[m]
	if w == nil {
		w = newModuleWorker(c, m)
		c.workers[m] = w
		go w.loop(c.baseCtx)
	}
	return w
}

// workerFor returns the worker for a native interface name, or nil when the
// name is not in the module range.
func (c *Collector) workerFor(iface string) *moduleWorker {
	candidates, err := parseModuleRange(c.cfg.ModuleRange)
	if err != nil {
		return nil
	}
	for _, m := range candidates {
		if c.ifaceName(m) == iface {
			return c.worker(m)
		}
	}
	return nil
}

// waitAll blocks until every task has run or been dropped.
func waitAll(tasks []*task) {
	for _, u := range tasks {
		u.wait()
	}
}
