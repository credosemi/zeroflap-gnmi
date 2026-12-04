package collector

// Firmware-update jobs. One job per request runs the per-module pipeline on
// every module in scope:
//
//	features (0x0041) -> product ID -> far-end guard -> version skip
//	-> uncommitted guard -> password -> download (blocks; cancel = Abort)
//	-> Complete -> Run -> module back + new image running -> Commit -> verify
//	-> re-read firmware into the store
//
// Each module's task runs on its own worker, so that module's collection waits
// while every other module carries on. At most firmware-concurrency modules
// update at once, and every CDB command or block takes its own op slot,
// so a minutes-long download never holds the bus between commands.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/credosemi/zf-gnmi/internal/fwcache"
	"github.com/credosemi/zf-gnmi/internal/fwimage"
	"github.com/credosemi/zf-gnmi/internal/jobs"
	"github.com/credosemi/zf-gnmi/internal/model"
)

const (
	// fwRecoverTimeout bounds waiting for a module to come back after Run, and
	// for Get FW Info to show the new image running.
	fwRecoverTimeout = 120 * time.Second
	fwRecoverPoll    = 250 * time.Millisecond
	// fwRunIdleWait bounds the wait for an idle CDB before Run; fwRunResetWait
	// is how long a module may stay ready after Run before it counts as having
	// ignored it (a reset shows within about 0.25 s on sysfs).
	fwRunIdleWait  = 5 * time.Second
	fwRunResetWait = 5 * time.Second
	// fwProgressStep is how often (in percent) a download logs progress.
	fwProgressStep = 10
)

// SetFirmwareCache gives the collector the uploaded-image cache firmware
// updates read from. Without one, firmware updates are refused.
func (c *Collector) SetFirmwareCache(cache *fwcache.Cache) { c.fwCache = cache }

// fwStopWait bounds how long shutdown waits for firmware jobs to stop (send
// Abort) before the transports close; under main's 15 s collector wait.
// fwAbortTimeout bounds one Abort, which is sent on a context of its own so it
// still goes out when the job's context has ended.
const (
	fwStopWait     = 10 * time.Second
	fwAbortTimeout = 8 * time.Second
)

// waitFirmwareJobs waits up to d for running firmware jobs to finish.
func (c *Collector) waitFirmwareJobs(d time.Duration) {
	done := make(chan struct{})
	go func() { c.fwJobs.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
		c.log.Warn("firmware jobs still running at shutdown; stopping without them", "waited", d)
	}
}

// acquireFirmware takes one of the firmware-concurrency slots for a whole
// module update. It is fanOut's gate, so a module waits for a slot before its
// task reaches its worker and keeps collecting meanwhile.
func (c *Collector) acquireFirmware(ctx context.Context) (func(), error) {
	select {
	case c.fwSlots <- struct{}{}:
		return func() { <-c.fwSlots }, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("not started: zf-gnmi stopping (%w)", ctx.Err())
	}
}

// StartFirmware starts a firmware job (op: update, run-image or commit) over
// the modules matching scope and returns its id and the number of modules
// planned. The job outlives the call.
func (c *Collector) StartFirmware(ctx context.Context, op model.OpKind, scope model.OpScope, req model.FirmwareRequest) (int64, int, error) {
	if err := req.Check(op); err != nil {
		return 0, 0, err
	}
	var img *fwimage.File
	release := func() {}
	if op == model.OpFirmwareUpdate {
		if c.fwCache == nil {
			return 0, 0, fmt.Errorf("firmware update unavailable: no image cache")
		}
		f, rel, err := c.fwCache.Get(req.Image)
		if err != nil {
			return 0, 0, err
		}
		img, release = f, rel
	}
	id := c.jobsReg.Start(op, firmwareScopeSummary(scope, req), model.OpQueued)
	modules := c.matchingModules(scope.MatchesInterface)
	if len(modules) == 0 {
		release()
		c.jobsReg.Finish(id, model.OpFailed, "no interfaces match the requested scope")
		return id, 0, fmt.Errorf("no interfaces match the requested scope")
	}
	linksFor := func(info cableInfo) int { return len(c.updateTargets(info, req)) }
	planned := 0
	for _, m := range modules {
		if info, ok := c.worker(m).peek(); ok && info.ready() {
			planned += linksFor(info)
		}
	}
	// The job outlives the request but not the daemon: on shutdown its tasks
	// see the collector's context end and abort any download in progress.
	runCtx := c.baseCtx
	c.fwJobs.Add(1)
	go func() {
		defer c.fwJobs.Done()
		defer release()
		done, failed, blocked := c.runFirmware(runCtx, id, op, scope, req, img, modules, linksFor)
		switch {
		case c.jobsReg.CancelRequested(id):
			c.jobsReg.Finish(id, model.OpCanceled, "canceled by operator")
		case failed > 0:
			c.jobsReg.Finish(id, model.OpFailed, fmt.Sprintf("%d modules failed", failed))
		case done == 0 && blocked > 0:
			c.jobsReg.Finish(id, model.OpBlocked, "all matched interfaces block this job")
		case done == 0:
			c.jobsReg.Finish(id, model.OpFailed, "no modules updated")
		default:
			c.jobsReg.Finish(id, model.OpCompleted, "")
		}
	}()
	return id, planned, nil
}

// firmwareScopeSummary labels a firmware job's scope.
func firmwareScopeSummary(scope model.OpScope, req model.FirmwareRequest) string {
	s := opScopeSummary(scope)
	if req.Remote {
		s = strings.TrimSpace(s + " far end")
		if req.Module != nil {
			s += fmt.Sprintf(" module%d", *req.Module)
		}
	}
	return s
}

// updateTargets lists the modules a request touches on one cable: the local
// module, or (opt-in) the far ends, optionally just one.
func (c *Collector) updateTargets(info cableInfo, req model.FirmwareRequest) []moduleLink {
	if !req.Remote {
		return []moduleLink{{target: "Local", module: 0, dport: 0}}
	}
	var out []moduleLink
	for _, l := range c.moduleLinksAt(info, "Remote") {
		if req.Module == nil || *req.Module == l.module {
			out = append(out, l)
		}
	}
	return out
}

// runFirmware fans the pipeline out over modules and folds the outcomes.
func (c *Collector) runFirmware(ctx context.Context, id int64, op model.OpKind, scope model.OpScope, req model.FirmwareRequest,
	img *fwimage.File, modules []int, linksFor func(cableInfo) int) (done, failed, blocked int) {
	named := scope.Interface != "" || len(scope.Interfaces) > 0
	spec := fanOutSpec{job: id, op: op, links: linksFor, disruptive: req.Disruptive(op), gate: c.acquireFirmware}
	res := fanOut(ctx, c, spec, modules, func(ctx context.Context, w *moduleWorker, info cableInfo) linkTally {
		return c.firmwareModule(ctx, id, op, req, img, w, info)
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
			done += r.result.ok
			failed += r.result.failed
		}
	}
	c.log.Info("firmware job complete", "job", id, "op", op, "done", done, "failed", failed, "blocked", blocked)
	return done, failed, blocked
}

// firmwareModule runs the pipeline for every target on one cable, local first,
// recording one result per target module.
func (c *Collector) firmwareModule(ctx context.Context, id int64, op model.OpKind, req model.FirmwareRequest,
	img *fwimage.File, w *moduleWorker, info cableInfo) linkTally {
	tally := linkTally{w: w}
	targets := c.updateTargets(info, req)
	c.jobsReg.Update(id, func(j *model.Job) { j.Counts.Active += len(targets) })
	record := func(label string, outcome model.Outcome, msg string) {
		r := jobs.Result{Iface: w.iface, Outcome: outcome, FromActive: true, Stdout: label + ": " + msg}
		if outcome != model.OutcomeSucceeded {
			r.Reason = label + ": " + msg
		}
		c.jobsReg.Record(id, r)
	}
	p := &fwPipeline{c: c, id: id, op: op, req: req, img: img, w: w, info: info,
		sess: newModuleSession(c.transport, w.module, info)}
	for i, l := range targets {
		label := eventLabel(w.iface, l.target, l.module)
		if c.jobsReg.CancelRequested(id) {
			record(label, model.OutcomeCanceled, "canceled by operator")
			continue
		}
		msg, err := p.run(ctx, l, label)
		if errors.Is(err, errFwCanceled) {
			// An operator cancel is not a module failure.
			record(label, model.OutcomeCanceled, err.Error())
			for _, rest := range targets[i+1:] {
				record(eventLabel(w.iface, rest.target, rest.module), model.OutcomeCanceled, "canceled by operator")
			}
			break
		}
		if err != nil {
			tally.fail(err)
			record(label, model.OutcomeFailed, err.Error())
			// Stop at the first failure; the module's remaining targets are
			// not attempted.
			for _, rest := range targets[i+1:] {
				record(eventLabel(w.iface, rest.target, rest.module), model.OutcomeCanceled,
					"not attempted after an earlier failure on this cable")
			}
			break
		}
		tally.ok++
		record(label, model.OutcomeSucceeded, msg)
	}
	return tally
}

// fwPipeline is one module's firmware job state.
type fwPipeline struct {
	c    *Collector
	id   int64
	op   model.OpKind
	req  model.FirmwareRequest
	img  *fwimage.File
	w    *moduleWorker
	info cableInfo
	sess *cdbSession

	features  *fwMgmtFeatures
	cmisRev   int
	revRead   bool
	resetDone bool // a local Run happened: re-characterise the module afterwards
	// committedEarly: Run left the module in low power, so the new image was
	// committed before a module reset (commitThenReset); no second commit.
	committedEarly bool
}

// tx runs fn as one bus transaction (one op slot).
func (p *fwPipeline) tx(ctx context.Context, fn func() error) error { return p.w.tx(ctx, fn) }

func (p *fwPipeline) log(format string, a ...any) {
	p.c.jobsReg.Log(p.id, p.w.iface+": "+fmt.Sprintf(format, a...))
}

// run executes the request on one target and returns the line recorded on
// success.
func (p *fwPipeline) run(ctx context.Context, l moduleLink, label string) (string, error) {
	tgt := fwTarget{remote: l.remote, dport: l.dport}
	p.w.at(l.dport, l.target, "")
	defer func() {
		if p.resetDone {
			// The module reset onto another image: its identity and static
			// capture (firmware revisions) are re-read at the next check.
			p.w.cable = cableEntry{}
		}
	}()
	before, err := p.fwInfo(ctx, tgt)
	if err != nil {
		return "", fmt.Errorf("read firmware info: %w", err)
	}
	var out string
	switch p.op {
	case model.OpFirmwareUpdate:
		out, err = p.update(ctx, tgt, label, before)
	case model.OpFirmwareRunImage:
		out, err = p.runImage(ctx, tgt, before)
	case model.OpFirmwareCommit:
		out, err = p.commit(ctx, tgt)
	default:
		err = fmt.Errorf("unsupported firmware operation %q", p.op)
	}
	if err != nil {
		return "", err
	}
	// Publish the new reading (ON_CHANGE subscribers see it now).
	if cerr := p.c.captureFirmware(ctx, p.w, l.target, p.info); cerr != nil {
		p.c.log.Debug("firmware re-read after update failed", "interface", p.w.iface, "err", cerr)
	}
	return out, nil
}

// update is the download / run / commit pipeline for one target.
func (p *fwPipeline) update(ctx context.Context, tgt fwTarget, label string, before *model.FirmwareInfo) (string, error) {
	if err := p.loadFeatures(ctx); err != nil {
		return "", err
	}
	pid, err := p.productID(ctx, tgt)
	if err != nil {
		return "", err
	}
	im, err := p.img.Select(fwimage.ProductID{Major: pid[0], Minor: pid[1]})
	if err != nil {
		return "", err
	}
	if tgt.remote {
		if err := p.farEndGuard(ctx, tgt); err != nil {
			return "", err
		}
	}
	want := im.Version
	running, committed := bankVersion(before, before.Operational), bankVersion(before, before.Administrative)
	from := "?"
	if running != nil {
		from = running.String()
	}
	// Skip only what is already in place. The inactive bank is never trusted:
	// after an aborted or rejected download it still reports its old version.
	if !p.req.Force && running != nil && running.Compare(want) == 0 {
		if committed != nil && committed.Compare(want) == 0 {
			return fmt.Sprintf("skipped: already running and committed %s", want), nil
		}
		if !p.req.Commit {
			return fmt.Sprintf("skipped: already running %s (not committed)", want), nil
		}
		if err := p.doCommit(ctx, tgt, want); err != nil {
			return "", err
		}
		return fmt.Sprintf("committed %s (it was already running)", want), nil
	}
	if err := uncommittedGuard(before); err != nil {
		return "", err
	}
	if err := p.password(ctx); err != nil {
		return "", err
	}
	start := time.Now()
	resume := func() {}
	if p.c.cfg.IsSONiC() && p.c.cfg.SonicFirmwarePauseDOM {
		r, err := p.c.pauseDOMPolling(ctx, p)
		if err != nil {
			return "", fmt.Errorf("pause xcvrd DOM polling: %w (set sonic-firmware-pause-dom: false to download without)", err)
		}
		resume = r
	}
	err = p.download(ctx, tgt, im)
	resume()
	if err != nil {
		return "", err
	}
	msg := fmt.Sprintf("downloaded %s (was running %s) in %s", want, from, time.Since(start).Round(time.Second))
	if !p.req.Run {
		return msg, nil
	}
	if err := p.doRun(ctx, tgt, &want, before); err != nil {
		return "", err
	}
	msg = fmt.Sprintf("%s; running %s", msg, want)
	if p.committedEarly {
		return msg + "; committed before a module reset (the switch powers the module up only after a reset)", nil
	}
	if !p.req.Commit {
		return msg + " (not committed)", nil
	}
	if err := p.doCommit(ctx, tgt, want); err != nil {
		return "", err
	}
	return msg + "; committed", nil
}

// uncommittedGuard refuses a download or Run while the running image is not
// committed. Then the inactive bank is the boot image: a download would
// overwrite it, and Run does not switch banks (seen on SONiC: running A
// uncommitted, Run reset the module back onto A).
func uncommittedGuard(fw *model.FirmwareInfo) error {
	if !fw.Uncommitted() {
		return nil
	}
	run, boot := strings.ToUpper(fw.Operational), strings.ToUpper(fw.Administrative)
	ver := func(bank string) string {
		if v := bankVersion(fw, strings.ToLower(bank)); v != nil {
			return " " + v.String()
		}
		return ""
	}
	return fmt.Errorf("image %s%s is running but not committed, and %s%s is the boot image: "+
		"commit the running image first (zfctl firmware commit)", run, ver(run), boot, ver(boot))
}

// runImage runs whatever the inactive bank holds (CDB Run Image on its own).
func (p *fwPipeline) runImage(ctx context.Context, tgt fwTarget, before *model.FirmwareInfo) (string, error) {
	inactive := otherBank(before.Operational)
	if inactive == "" || bankVersion(before, inactive) == nil {
		return "", fmt.Errorf("no image in the inactive bank to run")
	}
	want := *bankVersion(before, inactive)
	if err := uncommittedGuard(before); err != nil {
		return "", err
	}
	if err := p.password(ctx); err != nil {
		return "", err
	}
	if err := p.doRun(ctx, tgt, &want, before); err != nil {
		return "", err
	}
	return fmt.Sprintf("running %s (not committed)", want), nil
}

// commit commits the running image.
func (p *fwPipeline) commit(ctx context.Context, tgt fwTarget) (string, error) {
	fw, err := p.fwInfo(ctx, tgt)
	if err != nil {
		return "", err
	}
	running := bankVersion(fw, fw.Operational)
	if running == nil {
		return "", fmt.Errorf("cannot tell which image is running")
	}
	if !fw.Uncommitted() {
		return fmt.Sprintf("skipped: %s is already committed", running), nil
	}
	if err := p.doCommit(ctx, tgt, *running); err != nil {
		return "", err
	}
	return fmt.Sprintf("committed %s", running), nil
}

// errFwCanceled marks a pipeline stopped by an operator cancel, so it is
// recorded as canceled rather than failed.
var errFwCanceled = errors.New("canceled by operator")

// download sends one image: Start, the blocks, Complete. A cancel or a failure
// after Start sends Abort, except to a 1.x far end, which has none.
func (p *fwPipeline) download(ctx context.Context, tgt fwTarget, im *fwimage.Image) error {
	if err := p.tx(ctx, func() error { return p.sess.fwStart(ctx, tgt, im.Len()) }); err != nil {
		return fmt.Errorf("start download: %s", fwErrorText(err))
	}
	abort := func(cause error) error {
		if tgt.remote && !p.sess.v2() {
			return fmt.Errorf("%w (a telemetry 1.x far end has no Abort; its inactive bank holds a partial image)", cause)
		}
		actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), fwAbortTimeout)
		defer cancel()
		if err := p.tx(actx, func() error { return p.sess.fwAbort(actx, tgt) }); err != nil {
			return fmt.Errorf("%w (abort also failed: %s)", cause, fwErrorText(err))
		}
		return cause
	}
	data := padBlocks(im.Data, fwBlockSize)
	blocks := len(data) / fwBlockSize
	useEPL := p.features.SupportsEPL()
	if !useEPL && (tgt.remote || !p.features.SupportsLPL()) {
		return abort(fmt.Errorf("the module offers no usable firmware write mechanism (0x%02x)", p.features.WriteMechanism))
	}
	nextPct := fwProgressStep
	for i := 0; i < blocks; i++ {
		if p.c.jobsReg.CancelRequested(p.id) {
			return abort(fmt.Errorf("%w at block %d of %d; download aborted, the inactive bank holds no valid image", errFwCanceled, i, blocks))
		}
		if ctx.Err() != nil {
			return abort(fmt.Errorf("zf-gnmi stopping at block %d of %d; download aborted, the inactive bank holds no valid image", i, blocks))
		}
		addr := i * fwBlockSize
		block := data[addr : addr+fwBlockSize]
		var err error
		if useEPL {
			err = p.tx(ctx, func() error { return p.sess.fwWriteEPL(ctx, tgt, addr, block, 0) })
		} else {
			err = p.writeLPL(ctx, block, addr)
		}
		if err != nil && ctx.Err() != nil {
			return abort(fmt.Errorf("zf-gnmi stopping at block %d of %d; download aborted, the inactive bank holds no valid image", i, blocks))
		}
		if err != nil {
			return abort(fmt.Errorf("write block %d of %d: %s", i+1, blocks, fwErrorText(err)))
		}
		if pct := 100 * (i + 1) / blocks; pct >= nextPct || i+1 == blocks {
			p.log("download %d%% (%d of %d blocks)", pct, i+1, blocks)
			for nextPct <= pct {
				nextPct += fwProgressStep
			}
		}
	}
	if err := p.tx(ctx, func() error { return p.sess.fwComplete(ctx, tgt) }); err != nil {
		// The module validated and rejected the image (e.g. 0x73 CRC, 0x79 SKU).
		return fmt.Errorf("complete download: %s", fwErrorText(err))
	}
	return nil
}

// writeLPL writes data at addr in LPL chunks (local only).
func (p *fwPipeline) writeLPL(ctx context.Context, data []byte, addr int) error {
	for off := 0; off < len(data); off += lplMaxData {
		chunk := data[off:min(off+lplMaxData, len(data))]
		if err := p.tx(ctx, func() error { return p.sess.fwWriteLPL(ctx, addr+off, chunk) }); err != nil {
			return err
		}
	}
	return nil
}

// doRun runs the inactive image and waits for the target to come back running
// want, polling rather than sleeping a fixed time. Run's own result is not
// trusted: on EOS the request errors as the module resets under it.
func (p *fwPipeline) doRun(ctx context.Context, tgt fwTarget, want *fwimage.Version, before *model.FirmwareInfo) error {
	if !tgt.remote {
		p.waitCDBIdle(ctx)
	}
	if err := p.sendRun(ctx, tgt); err != nil {
		return err
	}
	if tgt.remote {
		return p.waitRunning(ctx, tgt, want, before)
	}
	if p.ignoredRun(ctx, tgt, before) {
		// Seen on Cumulus sysfs: a Run written right after Complete Download
		// is dropped (no reset), while the same Run a moment later works.
		p.log("the module did not reset after Run; sending Run again")
		p.waitCDBIdle(ctx)
		if err := p.sendRun(ctx, tgt); err != nil {
			return err
		}
	}
	p.resetDone = true
	if p.c.cfg.IsSONiC() {
		// Confirm the new image runs (CDB answers in low power)
		// before touching the ports, so a refused or failed Run costs no
		// admin toggle.
		if err := p.waitRunning(ctx, tgt, want, before); err != nil {
			// A module that reset but came back on the old image sits in low
			// power like any other: bring the link back, then report.
			var st model.ModuleState
			if p.tx(ctx, func() error {
				var e error
				st, e = p.sess.fwModuleState(ctx)
				return e
			}) == nil && st != model.ModuleReady {
				if !p.c.cfg.SonicFirmwarePortToggle {
					return fmt.Errorf("%w; the module is in low power: admin-toggle its ports to bring it back "+
						"(sonic-firmware-port-toggle is off)", err)
				}
				if rerr := p.c.sonicRecover(ctx, p); rerr != nil {
					return fmt.Errorf("%w; bringing the module back also failed: %v", err, rerr)
				}
				return fmt.Errorf("%w; the module had reset, its ports were admin-toggled to bring it back", err)
			}
			return err
		}
		return p.c.sonicRecover(ctx, p)
	}
	if r := p.resetter(); r != nil {
		stuck, err := p.waitReadyOrLowPower(ctx)
		if err != nil {
			return err
		}
		if stuck {
			return p.commitThenReset(ctx, r, tgt, want, before)
		}
	} else if err := p.c.fwRecover(ctx, p); err != nil {
		return err
	}
	return p.waitRunning(ctx, tgt, want, before)
}

// fwLowPowerWait is how long a Cumulus module may stay in low power after Run
// before the job treats it as one the switch will not power up again. A module
// that recovers by itself is ready within a few seconds. A variable so
// tests can shorten it.
var fwLowPowerWait = 20 * time.Second

// resetter is the transport's host-driven module reset, where the job may use
// it after Run: Cumulus (not SONiC or EOS) with
// cumulus-firmware-commit-before-reset on and a transport that has one (sysfs).
func (p *fwPipeline) resetter() moduleResetter {
	if p.c.cfg.IsSONiC() || p.c.cfg.IsEOS() || !p.c.cfg.CumulusFirmwareCommitBeforeReset {
		return nil
	}
	r, _ := p.sess.t.(moduleResetter)
	return r
}

// waitReadyOrLowPower waits up to fwLowPowerWait for the module to be ready
// after Run. stuck reports that it answered but stayed in low power: on a
// Spectrum switch under Cumulus the firmware does not power a module up again
// after it reset itself onto a new image. Anything else (not answering,
// another state) is left to fwRecover's longer wait.
func (p *fwPipeline) waitReadyOrLowPower(ctx context.Context) (stuck bool, err error) {
	deadline := time.Now().Add(fwLowPowerWait)
	var st model.ModuleState
	for {
		rerr := p.tx(ctx, func() error {
			var e error
			st, e = p.sess.fwModuleState(ctx)
			return e
		})
		if rerr == nil && st == model.ModuleReady {
			return false, nil
		}
		if time.Now().After(deadline) {
			if rerr == nil && st == model.ModuleLowPower {
				return true, nil
			}
			return false, p.c.fwRecover(ctx, p)
		}
		if !sleepCtx(ctx, fwRecoverPoll) {
			return false, ctx.Err()
		}
	}
}

// commitThenReset finishes a Run on a module the switch will not power up
// again: the new image runs, but only in low power, and the only way to high
// power is a module reset, which boots the committed image. So, with --commit:
//
//  1. confirm the new image is running (CDB answers in low power); if not,
//     reset back to the committed (old) image and fail, nothing committed;
//  2. commit it;
//  3. reset the module, which boots it with a full power-up;
//  4. verify it is ready and running and committed on the new image;
//  5. if that fails, roll back: run the old bank, commit it, reset again.
//
// The new image is committed before it is seen in high power: an image that
// stops answering CDB after the reset cannot be rolled back by the job.
// Without --commit a Run cannot complete here, so the module is reset back to
// its committed image and the job fails.
func (p *fwPipeline) commitThenReset(ctx context.Context, r moduleResetter, tgt fwTarget, want *fwimage.Version, before *model.FirmwareInfo) error {
	const why = "the module stays in low power after Run on this switch and reaches high power only from a reset, which boots the committed image"
	if p.op != model.OpFirmwareUpdate || !p.req.Commit || want == nil {
		if err := p.resetAndWait(ctx, r); err != nil {
			return fmt.Errorf("%s; resetting it back to its committed image also failed: %v", why, err)
		}
		return fmt.Errorf("%s: update with --commit to install a new image here (reset back to the committed image)", why)
	}
	if err := p.waitRunning(ctx, tgt, want, before); err != nil {
		if rerr := p.resetAndWait(ctx, r); rerr != nil {
			return fmt.Errorf("%w; nothing committed, and resetting back to the committed image also failed: %v", err, rerr)
		}
		return fmt.Errorf("%w; nothing committed, reset back to the committed image", err)
	}
	p.log("%s still in low power after Run: committing it before a module reset (%s)", want, why)
	if err := p.doCommit(ctx, tgt, *want); err != nil {
		if rerr := p.resetAndWait(ctx, r); rerr != nil {
			return fmt.Errorf("%w; resetting the module also failed: %v", err, rerr)
		}
		return fmt.Errorf("%w; module reset", err)
	}
	p.committedEarly = true
	err := p.resetAndWait(ctx, r)
	if err == nil {
		err = p.verifyRunningCommitted(ctx, tgt, *want)
	}
	if err == nil {
		p.log("module reset: %s running and committed", want)
		return nil
	}
	old := bankVersion(before, before.Operational)
	oldText := "the previous image"
	if old != nil {
		oldText = old.String()
	}
	p.log("%s did not come up after the reset (%v); rolling back to %s", want, err, oldText)
	if rbErr := p.rollback(ctx, r, tgt, before); rbErr != nil {
		return fmt.Errorf("%s did not come up after the reset: %v; rolling back to %s failed: %v (the module needs attention)",
			want, err, oldText, rbErr)
	}
	return fmt.Errorf("%s did not come up after the reset: %v; rolled back to %s (running and committed)", want, err, oldText)
}

// resetAndWait resets the module from the host and waits for it to be ready.
func (p *fwPipeline) resetAndWait(ctx context.Context, r moduleResetter) error {
	if err := p.tx(ctx, func() error { return r.resetModule(ctx, p.w.module) }); err != nil {
		return fmt.Errorf("module reset: %s", fwErrorText(err))
	}
	if !sleepCtx(ctx, fwRecoverPoll) {
		return ctx.Err()
	}
	if err := p.c.fwRecover(ctx, p); err != nil {
		return fmt.Errorf("after the module reset: %w", err)
	}
	return nil
}

// verifyRunningCommitted checks the module runs want and boots it next.
func (p *fwPipeline) verifyRunningCommitted(ctx context.Context, tgt fwTarget, want fwimage.Version) error {
	fw, err := p.fwInfo(ctx, tgt)
	if err != nil {
		return fmt.Errorf("read firmware info: %w", err)
	}
	if running := bankVersion(fw, fw.Operational); running == nil || running.Compare(want) != 0 {
		got := "an unknown image"
		if running != nil {
			got = running.String()
		}
		return fmt.Errorf("it is running %s, not %s", got, want)
	}
	if fw.Uncommitted() {
		return fmt.Errorf("%s is running but not committed", want)
	}
	return nil
}

// rollback returns the module to the image it ran before the update (before),
// committed: run that bank if it is not running, commit it, reset, verify.
func (p *fwPipeline) rollback(ctx context.Context, r moduleResetter, tgt fwTarget, before *model.FirmwareInfo) error {
	old := bankVersion(before, before.Operational)
	if old == nil {
		return fmt.Errorf("the previous image's version is unknown")
	}
	fw, err := p.fwInfo(ctx, tgt)
	if err != nil {
		return fmt.Errorf("the module does not answer: %w", err)
	}
	if fw.Operational != before.Operational {
		p.waitCDBIdle(ctx)
		if err := p.sendRun(ctx, tgt); err != nil {
			return err
		}
		if err := p.waitRunning(ctx, tgt, old, fw); err != nil {
			return err
		}
	}
	if err := p.doCommit(ctx, tgt, *old); err != nil {
		return err
	}
	if err := p.resetAndWait(ctx, r); err != nil {
		return err
	}
	return p.verifyRunningCommitted(ctx, tgt, *old)
}

// sendRun sends Run Image. An error from a module that resets mid-command is
// expected and only logged; a completed failure status means it refused.
func (p *fwPipeline) sendRun(ctx context.Context, tgt fwTarget) error {
	runErr := p.tx(ctx, func() error { return p.sess.fwRun(ctx, tgt, 0, 0, true) })
	if _, refused := cdbStatusOf(runErr); refused {
		// The module answered and said no: nothing was reset.
		return fmt.Errorf("the module refused Run: %s", fwErrorText(runErr))
	}
	if runErr != nil {
		p.log("Run request reported %v (expected if the module reset mid-command)", runErr)
	}
	return nil
}

// waitCDBIdle waits, up to fwRunIdleWait, for the module's CDB to report no
// command in progress, so Run is not written while it is still busy (the
// optoe path does this itself; sysfs and mlxreg writes do not).
func (p *fwPipeline) waitCDBIdle(ctx context.Context) {
	deadline := time.Now().Add(fwRunIdleWait)
	for {
		var st []byte
		err := p.tx(ctx, func() error {
			var e error
			st, e = p.sess.t.read(ctx, p.w.module, 0, cdbStatOff, 1)
			return e
		})
		if err == nil && len(st) == 1 && st[0]&0x80 == 0 {
			return
		}
		if time.Now().After(deadline) || !sleepCtx(ctx, fwRecoverPoll) {
			return
		}
	}
}

// ignoredRun reports whether a local module plainly ignored Run: it stayed
// ready for fwRunResetWait and still runs the old image. Both must hold, so a
// slow reset never gets a second Run (which would switch back).
func (p *fwPipeline) ignoredRun(ctx context.Context, tgt fwTarget, before *model.FirmwareInfo) bool {
	deadline := time.Now().Add(fwRunResetWait)
	for time.Now().Before(deadline) {
		var st model.ModuleState
		err := p.tx(ctx, func() error {
			var e error
			st, e = p.sess.fwModuleState(ctx)
			return e
		})
		if err != nil || st != model.ModuleReady {
			return false // resetting (or unreadable while it does)
		}
		if !sleepCtx(ctx, fwRecoverPoll) {
			return false
		}
	}
	fw, err := p.fwInfo(ctx, tgt)
	return err == nil && fw.Operational == before.Operational
}

// waitRunning waits for Get FW Info to show the new image running.
func (p *fwPipeline) waitRunning(ctx context.Context, tgt fwTarget, want *fwimage.Version, before *model.FirmwareInfo) error {
	deadline := time.Now().Add(fwRecoverTimeout)
	for {
		fw, err := p.fwInfo(ctx, tgt)
		if err == nil {
			running := bankVersion(fw, fw.Operational)
			switch {
			case fw.Operational != "" && fw.Operational != before.Operational && (want == nil || (running != nil && running.Compare(*want) == 0)):
				return nil
			case fw.Operational == before.Operational && time.Now().After(deadline.Add(-fwRecoverTimeout/2)):
				// Answering again but still on the old image: it refused the
				// run or fell back.
				return fmt.Errorf("the module is still running image %s after Run (it refused the new image or fell back)",
					strings.ToUpper(fw.Operational))
			}
		}
		if time.Now().After(deadline) {
			if err != nil {
				return fmt.Errorf("the module did not answer within %s of Run: %v", fwRecoverTimeout, err)
			}
			return fmt.Errorf("the new image was not running within %s of Run", fwRecoverTimeout)
		}
		if !sleepCtx(ctx, fwRecoverPoll) {
			return ctx.Err()
		}
	}
}

// doCommit commits the running image and checks it is now the boot image.
func (p *fwPipeline) doCommit(ctx context.Context, tgt fwTarget, want fwimage.Version) error {
	if err := p.password(ctx); err != nil {
		return err
	}
	if err := p.tx(ctx, func() error { return p.sess.fwCommit(ctx, tgt) }); err != nil {
		return fmt.Errorf("commit: %s", fwErrorText(err))
	}
	fw, err := p.fwInfo(ctx, tgt)
	if err != nil {
		return fmt.Errorf("read firmware info after commit: %w", err)
	}
	if committed := bankVersion(fw, fw.Administrative); committed == nil || committed.Compare(want) != 0 || fw.Uncommitted() {
		return fmt.Errorf("commit did not take: the boot image is not %s", want)
	}
	return nil
}

// fwRecover brings a local module back after Run on Cumulus and EOS: wait for
// it to report ready. (SONiC needs xcvrd re-triggered: sonicRecover.)
func (c *Collector) fwRecover(ctx context.Context, p *fwPipeline) error {
	deadline := time.Now().Add(fwRecoverTimeout)
	for {
		var st model.ModuleState
		err := p.tx(ctx, func() error {
			var e error
			st, e = p.sess.fwModuleState(ctx)
			return e
		})
		if err == nil && st == model.ModuleReady {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the module did not return to ready within %s of Run (state %s)", fwRecoverTimeout, st)
		}
		if !sleepCtx(ctx, fwRecoverPoll) {
			return ctx.Err()
		}
	}
}

func (p *fwPipeline) loadFeatures(ctx context.Context) error {
	if p.features != nil {
		return nil
	}
	return p.tx(ctx, func() error {
		f, err := p.sess.fwGetMgmtFeatures(ctx)
		if err != nil {
			return fmt.Errorf("the module does not support firmware update (0x0041: %s)", fwErrorText(err))
		}
		if !f.SupportsEPL() && !f.SupportsLPL() {
			return fmt.Errorf("the module does not support firmware download (write mechanism 0x%02x)", f.WriteMechanism)
		}
		p.features = f
		return nil
	})
}

func (p *fwPipeline) productID(ctx context.Context, tgt fwTarget) ([2]int, error) {
	var pid [2]int
	err := p.tx(ctx, func() error {
		var e error
		pid, e = p.sess.fwProductID(ctx, tgt)
		return e
	})
	if err != nil {
		return pid, fmt.Errorf("read product ID: %w", err)
	}
	return pid, nil
}

// farEndGuard refuses a far-end update whose module is another local module of
// this switch: it is updated from its own cage.
func (p *fwPipeline) farEndGuard(ctx context.Context, tgt fwTarget) error {
	var serial string
	if err := p.tx(ctx, func() error {
		var e error
		serial, e = p.sess.fwRemoteSerial(ctx, tgt.dport)
		return e
	}); err != nil {
		return fmt.Errorf("read the far end's serial: %w", err)
	}
	if serial == "" {
		return nil
	}
	if iface := p.c.localModuleWithSerial(serial, p.w.module); iface != "" {
		return fmt.Errorf("the far end (serial %s) is %s's module on this switch; update it from %s", serial, iface, iface)
	}
	return nil
}

// localModuleWithSerial names another module of this switch with serial, or "".
func (c *Collector) localModuleWithSerial(serial string, except int) string {
	c.mu.Lock()
	workers := make([]*moduleWorker, 0, len(c.workers))
	for m, w := range c.workers {
		if m != except {
			workers = append(workers, w)
		}
	}
	c.mu.Unlock()
	for _, w := range workers {
		if info, ok := w.peek(); ok && info.present && info.serial == serial {
			return w.iface
		}
	}
	return ""
}

// password sends the host password when the module's CMIS revision needs it.
func (p *fwPipeline) password(ctx context.Context) error {
	if !p.revRead {
		if err := p.tx(ctx, func() error {
			r, e := p.sess.fwCMISRevision(ctx)
			p.cmisRev = r
			return e
		}); err != nil {
			return fmt.Errorf("read CMIS revision: %w", err)
		}
		p.revRead = true
	}
	if !fwPasswordNeeded(p.cmisRev) {
		return nil
	}
	if err := p.tx(ctx, func() error { return p.sess.fwEnterPassword(ctx, p.c.cfg.FirmwarePassword) }); err != nil {
		return fmt.Errorf("enter password: %s", fwErrorText(err))
	}
	return nil
}

func (p *fwPipeline) fwInfo(ctx context.Context, tgt fwTarget) (*model.FirmwareInfo, error) {
	var fw *model.FirmwareInfo
	err := p.tx(ctx, func() error {
		var e error
		fw, e = p.sess.fwInfoOnce(ctx, tgt.remote, tgt.dport)
		return e
	})
	return fw, err
}

// bankVersion is the version in bank ("a" or "b"), or nil.
func bankVersion(fw *model.FirmwareInfo, bank string) *fwimage.Version {
	var s string
	switch bank {
	case "a":
		s = fw.ImageA
	case "b":
		s = fw.ImageB
	}
	if s == "" {
		return nil
	}
	v, err := fwimage.ParseVersion(s)
	if err != nil {
		return nil
	}
	return &v
}

func otherBank(bank string) string {
	switch bank {
	case "a":
		return "b"
	case "b":
		return "a"
	}
	return ""
}

// padBlocks pads b with 0xFF to a whole number of size-byte blocks, as the
// Credo tools do (the module's erased byte).
func padBlocks(b []byte, size int) []byte {
	out := append([]byte(nil), b...)
	for len(out)%size != 0 {
		out = append(out, 0xFF)
	}
	return out
}
